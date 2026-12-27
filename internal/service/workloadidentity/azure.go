package workloadidentity

import (
	"context"
	"errors"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/storageenv"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/hardenedcontract"
	portrestore "github.com/kubebao/openbao-operator/internal/port/restore"
)

// AzureTestReader reports whether a scheduled test names its own reader
// ServiceAccount. The generated default ServiceAccount is not a declaration.
func AzureTestReader(restore *api.OpenBaoRestore) bool {
	return portrestore.IsAzureRestoreTest(restore) && restore.Spec.TargetLifecycle == api.RestoreTargetLifecycleDisposable &&
		strings.TrimSpace(restore.Spec.ServiceAccountName) != ""
}

// EvaluateAzureStorage reads only the referenced storage Secret. A successful
// check selects a method locally. It cannot verify the principal or its grants.
func EvaluateAzureStorage(ctx context.Context, reader client.Reader, namespace string,
	target api.BackupTarget, readerServiceAccount bool,
) (Readiness, error) {
	var data map[string][]byte
	ref := target.CredentialsSecretRef
	if ref != nil && ref.Name != "" {
		secret, err := getSecret(ctx, reader, namespace, ref.Name)
		if apierrors.IsNotFound(err) {
			return Readiness{Status: metav1.ConditionFalse, Reason: constants.ReasonCredentialsSecretMissing,
				Message: fmt.Sprintf("Azure storage credentials Secret %s/%s was not found", namespace, ref.Name)}, nil
		}
		if err != nil {
			return Readiness{}, fmt.Errorf("read Azure storage Secret %s/%s: %w", namespace, ref.Name, err)
		}
		data = secret.Data
	}
	destination := storageenv.ResolveDestination(target)
	cfg := storageenv.AzureIdentityConfig{
		Container: strings.TrimSpace(destination.Bucket), Endpoint: strings.TrimSpace(destination.Endpoint),
		ConnectionString:      strings.TrimSpace(string(data["connectionString"])),
		AccountKey:            strings.TrimSpace(string(data["accountKey"])),
		AllowWorkloadIdentity: readerServiceAccount || hardenedcontract.HasStorageWorkloadIdentity(target),
	}
	if target.Azure != nil {
		cfg.StorageAccount = strings.TrimSpace(target.Azure.StorageAccount)
	}
	identity, err := storageenv.SelectAzureIdentity(cfg)
	if err != nil {
		// A connection string can replace the endpoint, but the request fixes
		// the account and container regardless of which credential is selected.
		canRepair := ref != nil && strings.TrimSpace(ref.Name) != "" && !errors.Is(err, storageenv.ErrAzureAccountOrContainer)
		return Readiness{Status: metav1.ConditionFalse, Reason: constants.ReasonCredentialsSecretInvalid,
			Message: "To use Azure storage, " + err.Error() + ".", AzureSecretCanRepair: canRepair}, nil
	}
	method, _, _ := strings.Cut(identity, ":")
	reason := readyReason
	if method == "workloadIdentity" {
		reason = constants.ReasonWorkloadIdentityConfigured
	}
	return Readiness{Status: metav1.ConditionTrue, Reason: reason, AzureIdentity: identity,
		Message: fmt.Sprintf("Selected Azure storage method %s. Verify the principal and its storage permissions.", method)}, nil
}
