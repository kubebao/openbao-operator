package openbaocluster

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/bootstrap"
	"github.com/kubebao/openbao-operator/internal/service/configuration"
	"github.com/kubebao/openbao-operator/internal/service/workload"
)

// CheckUpgrade reads the clusters in the operator's scope before a schema or
// controller upgrade. An empty namespace includes every namespace. Use a
// direct API reader so that missing access never looks like an empty cache.
func CheckUpgrade(ctx context.Context, reader client.Reader, namespace string) (int, error) {
	// Read the stored fields. The current types drop the ones that this release removes.
	var clusters unstructured.UnstructuredList
	clusters.SetGroupVersionKind(api.GroupVersion.WithKind("OpenBaoClusterList"))
	if err := reader.List(ctx, &clusters, client.InNamespace(namespace)); err != nil {
		return 0, fmt.Errorf("list OpenBaoClusters before the operator upgrade: %w", err)
	}
	remaining := clusters.GetRemainingItemCount()
	if clusters.GetContinue() != "" || (remaining != nil && *remaining != 0) {
		return 0, fmt.Errorf("cannot verify an incomplete list of OpenBaoClusters")
	}
	var failures []error
	for i := range clusters.Items {
		stored := &clusters.Items[i]
		c := &api.OpenBaoCluster{}
		err := runtime.DefaultUnstructuredConverter.FromUnstructured(stored.Object, c)
		if err == nil {
			err = errors.Join(checkRemovedFields(stored), checkUpgradeCluster(ctx, reader, c))
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("OpenBaoCluster %s: %w",
				client.ObjectKeyFromObject(&clusters.Items[i]), err))
		}
	}
	return len(clusters.Items), errors.Join(failures...)
}

// checkRemovedFields reports settings of the step-down Job. The controller now
// transfers leadership itself, so these fields no longer exist.
func checkRemovedFields(cluster *unstructured.Unstructured) error {
	var failures []error
	for _, field := range []string{
		"spec.upgrade.image", "spec.upgrade.jwtAuthRole", "spec.selfInit.oidc.additionalSubjects.upgrade",
	} {
		if _, found, err := unstructured.NestedFieldNoCopy(cluster.Object, strings.Split(field, ".")...); err != nil {
			failures = append(failures, err)
		} else if found {
			failures = append(failures, fmt.Errorf("remove %s, the controller no longer uses a step-down Job", field))
		}
	}
	return errors.Join(failures...)
}

// checkRefusedSettings reports settings that the previous operator accepted.
// The new controller would hold the cluster until they change.
func checkRefusedSettings(c *api.OpenBaoCluster) error {
	var pkcs11 error
	if c.Spec.Unseal != nil {
		pkcs11 = bootstrap.ValidatePKCS11Runtime(c.Spec.Unseal.PKCS11)
	}
	return errors.Join(portworkload.CheckReplicaLimits(c), configuration.ValidateAuditDevices(c), pkcs11)
}

func checkUpgradeCluster(ctx context.Context, reader client.Reader, c *api.OpenBaoCluster) error {
	if err := checkRefusedSettings(c); err != nil {
		return err
	}
	// A 0.7.1 restore lock carries only the request name. The new
	// controller cannot distinguish the owner from a recreated request.
	lock := c.Status.OperationLock
	if c.Annotations[constants.AnnotationRestoreHold] != "" || (lock != nil && lock.Operation == api.ClusterOperationRestore) {
		return fmt.Errorf("finish restore recovery with the previous operator before upgrading")
	}
	// The previous operator can have a step-down Job in progress.
	if c.Status.Upgrade != nil {
		return fmt.Errorf("finish the OpenBao upgrade with the previous operator before upgrading")
	}
	// Keep the preflight strict even though the controller can import a
	// switched pool if a scheduled backup starts after this check.
	if portworkload.HandoffPending(c) && lock != nil {
		return fmt.Errorf("wait for the previous operator to finish the operation before upgrading")
	}
	if _, err := workload.CheckRollingHandoff(ctx, reader, c); err != nil {
		return err
	}
	var current api.OpenBaoCluster
	if err := reader.Get(ctx, client.ObjectKeyFromObject(c), &current); err != nil {
		return fmt.Errorf("confirm the cluster after checking its voters: %w", err)
	}
	if c.UID == "" || c.UID != current.UID || c.ResourceVersion == "" || c.ResourceVersion != current.ResourceVersion {
		return fmt.Errorf("cluster changed during the upgrade check, run the check again")
	}
	return nil
}
