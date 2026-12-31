package helpers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	podNotFoundGracePeriod = 10 * time.Second
	maxPodsInSummary       = 10
)

// PodResult captures the final state and logs for a one-shot Pod.
type PodResult struct {
	Namespace string
	Name      string
	Phase     corev1.PodPhase
	Logs      string
}

func formatPodContainerStates(pod *corev1.Pod) string {
	if pod == nil {
		return "(no pod object)"
	}

	lines := make([]string, 0, len(pod.Status.ContainerStatuses)+len(pod.Status.InitContainerStatuses)+2)

	if len(pod.Status.InitContainerStatuses) > 0 {
		lines = append(lines, "init containers:")
		for _, st := range pod.Status.InitContainerStatuses {
			lines = append(lines, formatSingleContainerState(st))
		}
	}

	if len(pod.Status.ContainerStatuses) > 0 {
		lines = append(lines, "containers:")
		for _, st := range pod.Status.ContainerStatuses {
			lines = append(lines, formatSingleContainerState(st))
		}
	}

	if len(lines) == 0 {
		return "(no container statuses)"
	}
	return strings.Join(lines, "\n")
}

func formatSingleContainerState(st corev1.ContainerStatus) string {
	base := fmt.Sprintf("- %s ready=%t restartCount=%d", st.Name, st.Ready, st.RestartCount)
	if st.State.Waiting != nil {
		msg := strings.TrimSpace(st.State.Waiting.Message)
		if msg != "" {
			return fmt.Sprintf("%s state=Waiting reason=%s message=%s", base, st.State.Waiting.Reason, msg)
		}
		return fmt.Sprintf("%s state=Waiting reason=%s", base, st.State.Waiting.Reason)
	}
	if st.State.Terminated != nil {
		msg := strings.TrimSpace(st.State.Terminated.Message)
		if msg != "" {
			return fmt.Sprintf("%s state=Terminated reason=%s exitCode=%d message=%s",
				base, st.State.Terminated.Reason, st.State.Terminated.ExitCode, msg)
		}
		return fmt.Sprintf("%s state=Terminated reason=%s exitCode=%d",
			base, st.State.Terminated.Reason, st.State.Terminated.ExitCode)
	}
	if st.State.Running != nil {
		return fmt.Sprintf("%s state=Running", base)
	}
	return fmt.Sprintf("%s state=Unknown", base)
}

// RunPodUntilCompletion creates the given Pod and waits until it completes
// (Succeeded or Failed), then returns its logs.
func RunPodUntilCompletion(
	ctx context.Context,
	cfg *rest.Config,
	c client.Client,
	pod *corev1.Pod,
	timeout time.Duration,
) (*PodResult, error) {
	if cfg == nil {
		return nil, fmt.Errorf("rest config is required")
	}
	final, err := runExecutor(ctx, c, pod, timeout)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && final != nil {
			return nil, fmt.Errorf("waiting for pod %s to complete (last phase: %s): %w\n%s", client.ObjectKeyFromObject(pod), final.Status.Phase, err, formatTimedOutPodDetails(ctx, cfg, c, final))
		}
		return nil, err
	}

	logs, err := getPodLogs(ctx, cfg, c, final)
	if err != nil {
		return nil, fmt.Errorf("get pod logs for %s: %w", client.ObjectKeyFromObject(final), err)
	}
	if final.Status.Phase == corev1.PodFailed && strings.TrimSpace(logs) == "" {
		logs = "(no container logs)\n" + formatPodContainerStates(final)
	}
	return &PodResult{Namespace: final.Namespace, Name: final.Name, Phase: final.Status.Phase, Logs: logs}, nil
}

// runExecutor creates exactly one Pod. A name collision cannot supply a
// previous execution's outcome. Callers choose when to release the Pod.
func runExecutor(ctx context.Context, c client.Client, pod *corev1.Pod, timeout time.Duration) (*corev1.Pod, error) {
	if c == nil || pod == nil || pod.Namespace == "" || pod.Name == "" || pod.UID != "" || timeout <= 0 {
		return nil, fmt.Errorf("expected a client, a new namespaced Pod and a positive timeout")
	}
	key := client.ObjectKeyFromObject(pod)
	// A failed Create can still populate the response object. Only a
	// successful response gives the caller a UID it can clean up.
	created := pod.DeepCopy()
	if err := c.Create(ctx, created); err != nil {
		return nil, fmt.Errorf("create executor %s: %w", key, err)
	}
	pod.UID = created.UID
	if pod.UID == "" {
		return nil, fmt.Errorf("executor %s has no UID", key)
	}

	start := time.Now()
	var last *corev1.Pod
	err := wait.PollUntilContextTimeout(ctx, time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		current, err := readExecutor(ctx, c, pod)
		if apierrors.IsNotFound(err) {
			if last == nil && time.Since(start) < podNotFoundGracePeriod {
				return false, nil
			}
			summary, listErr := summarizePods(ctx, c, pod.Namespace)
			if listErr != nil {
				return false, fmt.Errorf("executor %s disappeared, diagnostics unavailable: %w", key, listErr)
			}
			return false, fmt.Errorf("executor %s disappeared, pods in namespace:\n%s", key, summary)
		}
		if err != nil {
			return false, err
		}
		last = current
		return current.Status.Phase == corev1.PodSucceeded || current.Status.Phase == corev1.PodFailed, nil
	})
	if err != nil {
		return last, fmt.Errorf("wait for executor %s: %w", key, err)
	}
	return last, nil
}

func readExecutor(ctx context.Context, c client.Client, pod *corev1.Pod) (*corev1.Pod, error) {
	current := &corev1.Pod{}
	key := client.ObjectKeyFromObject(pod)
	if err := c.Get(ctx, key, current); err != nil {
		return nil, err
	}
	if current.UID != pod.UID || current.DeletionTimestamp != nil {
		return nil, fmt.Errorf("lost executor %s UID %s", key, pod.UID)
	}
	return current, nil
}

func summarizePods(ctx context.Context, c client.Client, namespace string) (string, error) {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(namespace)); err != nil {
		return "", fmt.Errorf("failed to list pods: %w", err)
	}
	if len(pods.Items) == 0 {
		return "(no pods found)", nil
	}

	lines := make([]string, 0, min(len(pods.Items), maxPodsInSummary))
	for i := range pods.Items {
		if len(lines) >= maxPodsInSummary {
			break
		}
		pod := pods.Items[i]
		lines = append(lines, fmt.Sprintf("- %s phase=%s", pod.Name, pod.Status.Phase))
	}
	if len(pods.Items) > maxPodsInSummary {
		lines = append(lines, fmt.Sprintf("... and %d more", len(pods.Items)-maxPodsInSummary))
	}
	return strings.Join(lines, "\n"), nil
}

// The logs endpoint addresses a Pod by name. Discard its output if the
// executor changed between the phase observation and the log response.
func getPodLogs(ctx context.Context, cfg *rest.Config, c client.Client, pod *corev1.Pod) (string, error) {
	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return "", fmt.Errorf("failed to create clientset: %w", err)
	}

	req := clientset.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{})
	raw, err := req.DoRaw(ctx)
	if err != nil {
		return "", err
	}
	if _, err := readExecutor(ctx, c, pod); err != nil {
		return "", err
	}
	return string(raw), nil
}

func formatTimedOutPodDetails(ctx context.Context, cfg *rest.Config, c client.Client, pod *corev1.Pod) string {
	if pod == nil {
		return "(no pod object)"
	}

	sections := []string{formatPodContainerStates(pod)}
	if cfg == nil {
		return strings.Join(sections, "\n")
	}

	logs, err := getPodLogs(ctx, cfg, c, pod)
	if err != nil {
		sections = append(sections, fmt.Sprintf("log retrieval error: %v", err))
		return strings.Join(sections, "\n")
	}
	if strings.TrimSpace(logs) == "" {
		sections = append(sections, "(no container logs)")
		return strings.Join(sections, "\n")
	}

	sections = append(sections, "logs:")
	sections = append(sections, logs)
	return strings.Join(sections, "\n")
}

// DeletePodBestEffort releases only the executor that Create returned.
func DeletePodBestEffort(ctx context.Context, c client.Client, pod *corev1.Pod) error {
	if pod == nil || pod.UID == "" {
		return fmt.Errorf("cannot delete a Pod without its UID")
	}
	return client.IgnoreNotFound(c.Delete(ctx, pod, client.Preconditions{UID: &pod.UID}))
}
