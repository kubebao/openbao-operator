package helpers

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/sas"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Azurite's built-in development account is shared by the fixture and the test Jobs.
const (
	AzuriteAccountName = "devstoreaccount1"
	AzuriteAccountKey  = "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw=="
)

// AzuriteConfig defines how to run Azurite for Azure Blob Storage emulator testing.
type AzuriteConfig struct {
	Namespace string
	Name      string
	Image     string
	BlobPort  int32
}

// DefaultAzuriteConfig returns a default Azurite configuration.
func DefaultAzuriteConfig() AzuriteConfig {
	return AzuriteConfig{
		Name:     "azurite",
		Image:    envOrDefault(EnvAzuriteImage, DefaultAzuriteImage),
		BlobPort: 10000,
	}
}

// EnsureAzurite creates (or reuses) an Azurite Deployment + Service for Azure emulator testing.
// The service is reachable at http://<name>.<namespace>.svc:<blobPort>.
func EnsureAzurite(ctx context.Context, c client.Client, cfg AzuriteConfig) error {
	if c == nil {
		return fmt.Errorf("kubernetes client is required")
	}
	if cfg.Namespace == "" {
		return fmt.Errorf("namespace is required")
	}
	if cfg.Name == "" {
		return fmt.Errorf("name is required")
	}
	if cfg.Image == "" {
		return fmt.Errorf("image is required")
	}
	if cfg.BlobPort <= 0 {
		cfg.BlobPort = 10000
	}

	// Ensure namespace exists
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: cfg.Namespace,
		},
	}
	if err := c.Create(ctx, ns); err != nil && !errors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create namespace %s: %w", cfg.Namespace, err)
	}

	// Create Service
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cfg.Name,
			Namespace: cfg.Namespace,
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{
				"app": cfg.Name,
			},
			Ports: []corev1.ServicePort{
				{
					Name:       "blob",
					Port:       cfg.BlobPort,
					TargetPort: intstr.FromInt32(cfg.BlobPort),
					Protocol:   corev1.ProtocolTCP,
				},
			},
		},
	}
	if err := c.Create(ctx, svc); err != nil && !errors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create Azurite Service %s/%s: %w", cfg.Namespace, svc.Name, err)
	}

	// Create Deployment
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cfg.Name,
			Namespace: cfg.Namespace,
			Labels: map[string]string{
				"app": cfg.Name,
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app": cfg.Name,
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"app": cfg.Name,
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:            cfg.Name,
							Image:           cfg.Image,
							ImagePullPolicy: corev1.PullIfNotPresent,
							Ports: []corev1.ContainerPort{
								{
									ContainerPort: cfg.BlobPort,
									Name:          "blob",
								},
							},
							Args: []string{
								"azurite",
								"--blobHost", "::",
								"--blobPort", fmt.Sprintf("%d", cfg.BlobPort),
								"--skipApiVersionCheck",
								"--disableProductStyleUrl", // Required for IP-style URLs with account name in path
							},
							ReadinessProbe: &corev1.Probe{
								ProbeHandler: corev1.ProbeHandler{
									TCPSocket: &corev1.TCPSocketAction{
										Port: intstr.FromInt32(cfg.BlobPort),
									},
								},
								InitialDelaySeconds: 5,
								PeriodSeconds:       5,
								TimeoutSeconds:      3,
								FailureThreshold:    3,
							},
							LivenessProbe: &corev1.Probe{
								ProbeHandler: corev1.ProbeHandler{
									TCPSocket: &corev1.TCPSocketAction{
										Port: intstr.FromInt32(cfg.BlobPort),
									},
								},
								InitialDelaySeconds: 10,
								PeriodSeconds:       10,
								TimeoutSeconds:      3,
								FailureThreshold:    3,
							},
							SecurityContext: &corev1.SecurityContext{
								AllowPrivilegeEscalation: ptr.To(false),
								Capabilities: &corev1.Capabilities{
									Drop: []corev1.Capability{"ALL"},
								},
								// Note: Azurite image runs as root, so we cannot set RunAsNonRoot
							},
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("100m"),
									corev1.ResourceMemory: resource.MustParse("128Mi"),
								},
								Limits: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("200m"),
									corev1.ResourceMemory: resource.MustParse("512Mi"),
								},
							},
						},
					},
				},
			},
		},
	}

	if err := c.Create(ctx, deployment); err != nil && !errors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create Azurite Deployment %s/%s: %w", cfg.Namespace, cfg.Name, err)
	}

	// Wait for Deployment to be ready
	return waitForDeploymentReady(ctx, c, cfg.Namespace, cfg.Name, "Azurite")
}

// CreateAzuriteContainer uses the Kubernetes Service proxy to initialize the
// emulator without pulling a separate Azure CLI image.
func CreateAzuriteContainer(ctx context.Context, restCfg *rest.Config, cfg AzuriteConfig, name string) error {
	if restCfg == nil || restCfg.Host == "" {
		return fmt.Errorf("missing Kubernetes API server")
	}
	if cfg.Namespace == "" || cfg.Name == "" || name == "" {
		return fmt.Errorf("missing Azurite namespace, Service or container name")
	}
	server, _, err := rest.DefaultServerUrlFor(restCfg)
	if err != nil {
		return fmt.Errorf("resolve Kubernetes API server: %w", err)
	}
	endpoint := server.JoinPath("api/v1/namespaces", cfg.Namespace, "services", "http:"+cfg.Name+":blob",
		"proxy", AzuriteAccountName, name)

	// The API server handles the Authorization header. Authorize only container
	// creation in the emulator with a short-lived shared access signature.
	cred, err := azblob.NewSharedKeyCredential(AzuriteAccountName, AzuriteAccountKey)
	if err != nil {
		return fmt.Errorf("configure Azurite development account: %w", err)
	}
	access, err := (sas.AccountSignatureValues{
		Permissions:   (&sas.AccountPermissions{Create: true}).String(),
		ResourceTypes: (&sas.AccountResourceTypes{Container: true}).String(),
		ExpiryTime:    time.Now().UTC().Add(time.Minute),
	}).SignWithSharedKey(cred)
	if err != nil {
		return fmt.Errorf("sign Azurite container request: %w", err)
	}
	transport, err := rest.TransportFor(restCfg)
	if err != nil {
		return fmt.Errorf("create Kubernetes API transport: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint.String(), nil)
	if err != nil {
		return fmt.Errorf("build Azurite container request: %w", err)
	}
	req.URL.RawQuery = "restype=container&" + access.Encode()
	req.Header.Set("x-ms-version", access.Version())
	err = wait.PollUntilContextTimeout(ctx, time.Second, defaultHTTPTimeout, true, func(ctx context.Context) (bool, error) {
		resp, err := transport.RoundTrip(req.Clone(ctx))
		if err != nil {
			return false, fmt.Errorf("send Service proxy request: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()

		switch resp.StatusCode {
		case http.StatusCreated:
			return true, nil
		case http.StatusConflict:
			if resp.Header.Get("x-ms-error-code") == string(bloberror.ContainerAlreadyExists) {
				return true, nil
			}
		case http.StatusServiceUnavailable:
			// The Service can briefly have no ready endpoints after Deployment readiness.
			return false, nil
		}
		return false, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	})
	if err != nil {
		return fmt.Errorf("create Azurite container %q through Service %s/%s: %w", name, cfg.Namespace, cfg.Name, err)
	}
	return nil
}
