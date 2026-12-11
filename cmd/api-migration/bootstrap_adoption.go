package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

const bootstrapAdoptionPolicy = "openbao-restrict-bootstrap-voter-adoption"

// bootstrapAdoptionKey locates the release's permit data without editing any
// chart-managed policy or accepting parameters from a tenant namespace.
func (p *Procedure) bootstrapAdoptionKey(ctx context.Context) (*client.ObjectKey, error) {
	lock, err := p.installedPolicy(ctx, lockPolicySuffix)
	if err != nil {
		return nil, err
	}
	prefix := strings.TrimSuffix(lock.Name, lockPolicySuffix)
	policyName := prefix + bootstrapAdoptionPolicy
	var policy admissionv1.ValidatingAdmissionPolicy
	if err := p.kube.client.Get(ctx, client.ObjectKey{Name: policyName}, &policy); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil // The older installation has no adoption guard.
		}
		return nil, err
	}
	var binding admissionv1.ValidatingAdmissionPolicyBinding
	if err := p.kube.client.Get(ctx, client.ObjectKey{Name: policyName + "-binding"}, &binding); err != nil {
		return nil, err
	}
	key := client.ObjectKey{Namespace: p.plan.Config.OperatorNamespace, Name: prefix + constants.BootstrapVoterAdoptionsName}
	ref := binding.Spec.ParamRef
	if binding.Spec.PolicyName != policyName || ref == nil || ref.Name != key.Name || ref.Namespace != key.Namespace {
		return nil, fmt.Errorf("bootstrap adoption policy must bind to %s", key)
	}
	return &key, nil
}

func (p *Procedure) withBootstrapAdoptions(ctx context.Context, run func() (string, error)) (string, error) {
	key, err := p.bootstrapAdoptionKey(ctx)
	if err != nil {
		return "", err
	}
	if key != nil {
		if err := p.operatorsStopped(ctx); err != nil {
			return "", fmt.Errorf("bootstrap adoption permits require every operator to be stopped: %w", err)
		}
		var permits corev1.ConfigMap
		if err := p.kube.client.Get(ctx, *key, &permits); err != nil {
			return "", fmt.Errorf("read bootstrap adoption permits before moving StatefulSets: %w", err)
		}
		if permits.Immutable != nil && *permits.Immutable {
			return "", fmt.Errorf("bootstrap adoption permit store %s must be mutable before moving StatefulSets", key)
		}
		if permits.Data == nil {
			permits.Data = map[string]string{}
		}
		permits.Data["bootstrap-adoption-preflight"] = "dry-run"
		if err := p.kube.client.Update(ctx, &permits, client.DryRunAll); err != nil {
			return "", fmt.Errorf("check bootstrap adoption permit write access before moving StatefulSets: %w", err)
		}
	}
	p.kube.adoptionPermits = key
	defer func() { p.kube.adoptionPermits = nil }()
	return run()
}

func (p *Procedure) requireNoBootstrapAdoptions(ctx context.Context) error {
	key, err := p.bootstrapAdoptionKey(ctx)
	if err != nil || key == nil {
		return err
	}
	var permits corev1.ConfigMap
	if err := p.kube.client.Get(ctx, *key, &permits); err != nil {
		return err
	}
	if len(permits.Data) != 0 {
		return fmt.Errorf("bootstrap adoption permits in %s have not been revoked", key)
	}
	return nil
}

type bootstrapAdoptionRecord struct {
	StatefulSetUID types.UID `json:"statefulSetUID"`
	PodUID         types.UID `json:"podUID,omitempty"`
	CompletedFor   types.UID `json:"completedFor,omitempty"`
}

func (k *Kube) recordBootstrapAdoption(ctx context.Context, path string, set *appsv1.StatefulSet) error {
	if k.adoptionPermits == nil {
		return nil
	}
	record := bootstrapAdoptionRecord{StatefulSetUID: set.UID}
	if set.Spec.Template.Labels[constants.LabelOpenBaoWorkloadPool] == constants.LabelValueOpenBaoWorkloadPoolReadReplica {
		return writePrivateJSON(path+".adoption", record)
	}
	pod := &corev1.Pod{}
	err := k.client.Get(ctx, client.ObjectKey{Namespace: set.Namespace, Name: set.Name + "-0"}, pod)
	switch {
	case apierrors.IsNotFound(err):
		// If the old controller can still create an ordinal-zero Pod, retry
		// while it still owns the StatefulSet. An orphan cannot prove custody.
		if set.Spec.Replicas == nil || *set.Spec.Replicas != 0 ||
			set.Status.Replicas != 0 || set.Status.ObservedGeneration < set.Generation {
			return fmt.Errorf("wait for bootstrap Pod %s-0 before orphaning the StatefulSet", set.Name)
		}
	case err != nil:
		return err
	case pod.Labels[constants.LabelOpenBaoWorkloadPool] == constants.LabelValueOpenBaoWorkloadPoolReadReplica:
		// Admission only guards the first voter, not the read replica pool.
	case !pod.DeletionTimestamp.IsZero():
		return fmt.Errorf("wait for terminating bootstrap Pod %s to be replaced before orphaning the StatefulSet", pod.Name)
	default:
		if !resourceownership.HasExactControllerOwnerReference(pod, set, appsv1.SchemeGroupVersion.WithKind(statefulSetKind)) {
			return fmt.Errorf("cannot record bootstrap Pod %s without its original StatefulSet controller", pod.Name)
		}
		record.PodUID = pod.UID
	}
	return writePrivateJSON(path+".adoption", record)
}

func (k *Kube) setBootstrapAdoption(ctx context.Context, podUID types.UID, value string, grant bool) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var permits corev1.ConfigMap
		if err := k.client.Get(ctx, *k.adoptionPermits, &permits); err != nil {
			return err
		}
		key := string(podUID)
		existing, found := permits.Data[key]
		if found && existing != value {
			return fmt.Errorf("bootstrap Pod UID %s has a permit for a different StatefulSet", podUID)
		}
		if found == grant {
			return nil
		}
		if grant {
			if permits.Data == nil {
				permits.Data = map[string]string{}
			}
			permits.Data[key] = value
		} else {
			delete(permits.Data, key)
		}
		return k.client.Update(ctx, &permits)
	})
}

func (k *Kube) bootstrapAdoptionPermit(path string, desired *appsv1.StatefulSet) (bootstrapAdoptionRecord, error) {
	var record bootstrapAdoptionRecord
	if k.adoptionPermits == nil || !recordedStatefulSetRecreation(path, desired) {
		return record, nil
	}
	data, err := os.ReadFile(path + ".adoption")
	if err != nil {
		return record, fmt.Errorf("read saved bootstrap adoption for StatefulSet %s: %w", desired.Name, err)
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return record, fmt.Errorf("decode saved bootstrap adoption for StatefulSet %s: %w", desired.Name, err)
	}
	expected := &appsv1.StatefulSet{}
	before, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(before, expected) != nil || record.StatefulSetUID != expected.UID {
		return record, fmt.Errorf("bootstrap adoption record does not match the saved StatefulSet %s", desired.Name)
	}
	return record, nil
}

func (k *Kube) waitStatefulSetAdoption(ctx context.Context, path string, desired *appsv1.StatefulSet) (result error) {
	record, err := k.bootstrapAdoptionPermit(path, desired)
	if err != nil {
		return err
	}
	podUID := record.PodUID
	if record.CompletedFor == desired.UID {
		podUID = ""
	}
	if podUID != "" {
		podName := desired.Name + "-0"
		permit := desired.Namespace + "/" + podName + "/" + desired.Name + "/" + string(desired.UID)
		defer func() {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if err := k.setBootstrapAdoption(cleanupCtx, podUID, permit, false); err != nil {
				result = errors.Join(result, fmt.Errorf("revoke bootstrap adoption for %s: %w", podName, err))
			}
			if result == nil {
				record.CompletedFor = desired.UID
				result = writePrivateJSON(path+".adoption", record)
			}
		}()
		if err := k.setBootstrapAdoption(ctx, podUID, permit, true); err != nil {
			return fmt.Errorf("grant bootstrap adoption for %s: %w", podName, err)
		}
	}
	return k.wait(ctx, "StatefulSet "+desired.Name+" Pod adoption", func(ctx context.Context) (bool, error) {
		return podsAdopted(ctx, k, desired, savedReady(path), podUID)
	})
}

// The destination cannot establish creation provenance for an existing legacy
// voter. A paused cluster with no voter yet can create one after migration.
func requireSourceBootstrap(ctx context.Context, k *Kube, cluster ClusterPlan, source *unstructured.Unstructured) error {
	initialized, _, err := unstructured.NestedBool(source.Object, "status", "initialized")
	if err != nil || initialized {
		return err
	}
	sets, err := ownedStatefulSets(ctx, k, cluster.source())
	if err != nil {
		return err
	}
	for i := range sets {
		set := &sets[i]
		if set.Spec.Template.Labels[constants.LabelOpenBaoWorkloadPool] == constants.LabelValueOpenBaoWorkloadPoolReadReplica {
			continue
		}
		id := set.Annotations[constants.AnnotationBootstrapCreationID]
		if id == "" || set.Spec.Template.Annotations[constants.AnnotationBootstrapCreationID] != id {
			return fmt.Errorf("finish initialization of StatefulSet %s on the source operator before migrating", set.Name)
		}
	}
	return nil
}

func sourceWorkloadSettled(ctx context.Context, k *Kube, cluster ClusterPlan, source *unstructured.Unstructured) error {
	if err := requireSourceBootstrap(ctx, k, cluster, source); err != nil {
		return err
	}
	return workloadSettled(ctx, k, cluster)
}
