// Package collect orchestrates caller-scoped shared client reads.
package collect

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/kubebao/openbao-operator-cli/clikit/commandline"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/client/adapter"
	clientcollect "github.com/kubebao/openbao-operator/client/collect"
	"github.com/kubebao/openbao-operator/client/diagnose"
	shared "github.com/kubebao/openbao-operator/client/evidence"
)

const (
	maxCandidates = 1000
)

type Options struct {
	Entry          string
	TargetName     string
	Kubeconfig     string
	Context        string
	Namespace      string
	Name           string
	APIGroup       string
	RequestTimeout time.Duration
	UserAgent      string
}

// Client pins the selected API group and UID after its first successful read.
// Status reads discovery and the named cluster only. Doctor declares additional scopes.
type Client struct {
	shared   *clientcollect.Client
	contract adapter.Contract
	target   evidence.Target
	origin   string
	uid      string
	timeout  time.Duration
}

func NewClient(options Options) (*Client, error) {
	if len(validation.IsDNS1123Subdomain(options.Name)) != 0 {
		return nil, errors.New("cluster name must be a Kubernetes DNS subdomain")
	}
	return newClient(options)
}

// NewListClient selects a context and namespace without a cluster name. Use it only with List.
func NewListClient(options Options) (*Client, error) {
	if options.Name != "" {
		return nil, errors.New("a list client does not select a cluster name")
	}
	return newClient(options)
}

func newClient(options Options) (*Client, error) {
	connection, err := connect(options)
	if err != nil {
		return nil, err
	}
	return connection.Client, nil
}

// ControlClient shares a validated API endpoint and transport between the
// initial read, a single guarded request and later read-only checks.
type ControlClient struct {
	*Client
	endpoint  string
	transport http.RoundTripper
}

// Connection returns the endpoint and transport used for the pinned read.
func (c *ControlClient) Connection() (string, http.RoundTripper) {
	return c.endpoint, c.transport
}

// NewControlClient requires a complete identity before loading credentials.
func NewControlClient(options Options) (*ControlClient, error) {
	if options.Entry != "" && options.TargetName == "" {
		return nil, errors.New("hosted controls require --target NAME before cluster")
	}
	if options.Kubeconfig == "" || options.Context == "" || options.Namespace == "" || options.APIGroup == "" ||
		len(validation.IsDNS1123Subdomain(options.Name)) != 0 {
		return nil, errors.New("controls require --kubeconfig FILE, --context, --namespace, --api-group and a valid cluster name")
	}
	return connect(options)
}

func connect(options Options) (*ControlClient, error) {
	if options.APIGroup != "" && options.APIGroup != "openbao.org" && options.APIGroup != "kubebao.org" {
		return nil, errors.New("unsupported API group: use kubebao.org or openbao.org")
	}
	if options.Namespace != "" && len(validation.IsDNS1123Label(options.Namespace)) != 0 {
		return nil, errors.New("invalid Kubernetes namespace")
	}
	if options.RequestTimeout <= 0 {
		return nil, errors.New("request timeout must be greater than zero")
	}
	if options.Entry != "" && options.Kubeconfig == "" {
		return nil, errors.New("hosted live reads require --kubeconfig FILE")
	}
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = options.Kubeconfig
	rules.WarnIfAllMissing = false
	rules.MigrationRules = nil
	raw, err := rules.Load()
	if err != nil {
		return nil, errors.New("cannot load kubeconfig; check --kubeconfig and KUBECONFIG")
	}
	if len(raw.Contexts) == 0 {
		return nil, errors.New("no contexts in kubeconfig. Select a file with --kubeconfig FILE or set KUBECONFIG")
	}
	contextName := options.Context
	if contextName == "" {
		contextName = raw.CurrentContext
	}
	selected, ok := raw.Contexts[contextName]
	if !ok || selected == nil {
		return nil, errors.New("selected Kubernetes context does not exist. Run kubectl config get-contexts and select --context NAME")
	}
	loader := clientcmd.NewNonInteractiveClientConfig(
		*raw,
		contextName,
		&clientcmd.ConfigOverrides{Context: clientcmdapi.Context{Namespace: options.Namespace}},
		rules,
	)
	namespace, _, err := loader.Namespace()
	if err != nil || len(validation.IsDNS1123Label(namespace)) != 0 {
		return nil, errors.New("cannot resolve a valid Kubernetes namespace; check --namespace and kubeconfig")
	}
	config, err := loader.ClientConfig()
	if err != nil {
		return nil, errors.New("cannot configure Kubernetes access; check the selected kubeconfig context and credentials")
	}
	config.Timeout = options.RequestTimeout
	config.UserAgent = options.UserAgent
	config.WarningHandler = rest.NoWarnings{}
	transport, err := rest.TransportFor(config)
	if err != nil {
		return nil, errors.New("cannot initialize Kubernetes transport")
	}
	client, err := clientcollect.NewClient(config.Host, transport)
	if err != nil {
		return nil, errors.New("cannot initialize bounded Kubernetes access")
	}
	// The origin is stable for this kubeconfig cluster and endpoint, without serializing the endpoint or credentials.
	sum := sha256.Sum256([]byte(selected.Cluster + "\x00" + config.Host))
	selection := &evidence.Selection{
		Context: contextName, Entry: options.Entry, Target: options.TargetName,
		Merged: len(rules.GetLoadingPrecedence()) > 1,
	}
	clientState := &Client{
		shared:  client,
		origin:  "kubeconfig:" + hex.EncodeToString(sum[:16]),
		timeout: options.RequestTimeout,
		target: evidence.Target{
			Selection:         selection,
			DeclaredTarget:    options.TargetName,
			Context:           commandline.Clean(contextName),
			KubernetesCluster: commandline.Clean(selected.Cluster),
			Namespace:         namespace,
			Name:              options.Name,
			APIGroup:          options.APIGroup,
		},
	}
	return &ControlClient{Client: clientState, endpoint: config.Host, transport: transport}, nil
}

func (c *Client) request(contract adapter.Contract, group, version, resource string, action shared.ReadAction) clientcollect.Request {
	limits := clientcollect.DefaultLimits()
	limits.MaxPages, limits.MaxCandidates, limits.PageSize = 16, maxCandidates, 100
	limits.MaxBytes, limits.MaxRetainedBytes, limits.MaxResponseBytes = 16*1024*1024, 16*1024*1024, 8*1024*1024
	limits.Timeout = c.timeout
	projection := adapter.DefaultProjectionLimits()
	projection.MaxBytes = limits.MaxResponseBytes
	scope := shared.Scope{Origin: c.origin, Group: group, Version: version, Resource: resource, Action: action}
	if action != shared.ReadDiscovery {
		scope.Namespace = c.target.Namespace
	}
	if action == shared.ReadGet {
		scope.Name = c.target.Name
	}
	return clientcollect.Request{Scope: scope, Contract: contract, Limits: limits, Projection: projection}
}

func (c *Client) clusterRequest() clientcollect.Request {
	request := c.request(c.contract, c.target.APIGroup, "v1alpha1", "openbaoclusters", shared.ReadGet)
	request.ExpectedUID = c.uid
	return request
}

func (c *Client) Collect(ctx context.Context) evidence.Snapshot {
	snapshot := evidence.Snapshot{
		SchemaVersion: "v1",
		ResultCode:    "completed",
		StartedAt:     time.Now().UTC(),
		Target:        c.target,
		Collection:    []evidence.Step{},
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	c.collect(ctx, &snapshot)
	snapshot.CompletedAt = time.Now().UTC()
	return snapshot
}

func (c *Client) collect(ctx context.Context, snapshot *evidence.Snapshot) {
	if c.contract == "" && !c.selectAPI(ctx, snapshot) {
		return
	}
	result, err := c.shared.Clusters(ctx, c.clusterRequest())
	if err != nil {
		snapshot.ResultCode = "incomplete"
		return
	}
	var ref *shared.Reference
	if len(result.Observations) == 1 {
		ref = &result.Observations[0].Reference
	}
	snapshot.Collection = append(snapshot.Collection, evidence.ReadStep(result.Collection, ref))
	if result.Collection.Outcome != shared.CollectionComplete || len(result.Observations) != 1 {
		snapshot.ResultCode = "incomplete"
		switch result.Collection.Outcome {
		case shared.CollectionDeleted:
			snapshot.ResultCode = "not_found"
			if c.uid != "" {
				snapshot.ResultCode = "resource_deleted"
			}
		case shared.CollectionReplaced:
			snapshot.ResultCode = "resource_replaced"
		case shared.CollectionInvalid:
			snapshot.ResultCode = "invalid_resource"
		}
		return
	}
	cluster := result.Observations[0]
	c.uid = cluster.Reference.Identity.UID
	c.target.UID = c.uid
	snapshot.Target = c.target
	snapshot.Observation = &evidence.Observation{Cluster: &cluster}
	snapshot.NormalizedEvidence = &diagnose.Capture{
		Clusters: []diagnose.ClusterInput{
			{
				Subject:     cluster.Reference.Identity,
				Observation: &cluster,
				Collection:  result.Collection,
			},
		},
	}
}

func discovered(value shared.Discovery) bool {
	return value.State == shared.ObjectReported && value.Kind.Value != nil && *value.Kind.Value == "OpenBaoCluster" &&
		value.Namespaced.Value != nil &&
		*value.Namespaced.Value
}
