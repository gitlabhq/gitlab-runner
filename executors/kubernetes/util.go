package kubernetes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
	api "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	restclient "k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	"gitlab.com/gitlab-org/gitlab-runner/executors/kubernetes/internal/watchers"
)

type kubeConfigProvider func(config *common.KubernetesConfig) (*restclient.Config, error)

type resourceQuantityError struct {
	resource string
	value    string
	inner    error
}

func (r *resourceQuantityError) Error() string {
	return fmt.Sprintf("parsing resource %q with value %q: %q", r.resource, r.value, r.inner)
}

func (r *resourceQuantityError) Is(err error) bool {
	t, ok := err.(*resourceQuantityError)
	return ok && r.resource == t.resource && r.value == t.value && r.inner == t.inner
}

var (
	// inClusterConfig parses kubernetes configuration reading in cluster values
	inClusterConfig kubeConfigProvider = func(_ *common.KubernetesConfig) (*restclient.Config, error) { return restclient.InClusterConfig() }
	// defaultKubectlConfig parses kubectl configuration ad loads the default cluster
	defaultKubectlConfig kubeConfigProvider = loadDefaultKubectlConfig
)

func getKubeClientConfig(
	config *common.KubernetesConfig,
	overwrites *overwrites,
) (kubeConfig *restclient.Config, err error) {
	if config.Host != "" {
		kubeConfig, err = getOutClusterClientConfig(config)
	} else {
		kubeConfig, err = guessClientConfig(config)
	}
	if err != nil {
		return nil, err
	}

	// apply overwrites
	if overwrites.bearerToken != "" {
		kubeConfig.BearerToken = overwrites.bearerToken
	}

	kubeConfig.UserAgent = common.AppVersion.UserAgent()

	return kubeConfig, nil
}

func getOutClusterClientConfig(config *common.KubernetesConfig) (*restclient.Config, error) {
	kubeConfig := &restclient.Config{
		Host:        config.Host,
		BearerToken: config.BearerToken,
		TLSClientConfig: restclient.TLSClientConfig{
			CAFile: config.CAFile,
		},
	}

	// certificate based auth
	if config.CertFile != "" {
		if config.KeyFile == "" || config.CAFile == "" {
			return nil, fmt.Errorf("ca file, cert file and key file must be specified when using file based auth")
		}

		kubeConfig.TLSClientConfig.CertFile = config.CertFile
		kubeConfig.TLSClientConfig.KeyFile = config.KeyFile
	}

	return kubeConfig, nil
}

func guessClientConfig(config *common.KubernetesConfig) (*restclient.Config, error) {
	// Try in cluster config first
	if inClusterCfg, err := inClusterConfig(config); err == nil {
		return inClusterCfg, nil
	}

	// in cluster config failed. Reading default kubectl config
	return defaultKubectlConfig(config)
}

func loadDefaultKubectlConfig(config *common.KubernetesConfig) (*restclient.Config, error) {
	cmdConfig, err := clientcmd.NewDefaultClientConfigLoadingRules().Load()
	if err != nil {
		return nil, err
	}

	if config.Context != "" {
		return clientcmd.NewNonInteractiveClientConfig(*cmdConfig, config.Context, &clientcmd.ConfigOverrides{}, clientcmd.NewDefaultClientConfigLoadingRules()).ClientConfig()
	}

	return clientcmd.NewDefaultClientConfig(*cmdConfig, &clientcmd.ConfigOverrides{}).ClientConfig()
}

func getContainerStatus(containerStatuses []api.ContainerStatus, containerName string) (api.ContainerStatus, bool) {
	for i := range containerStatuses {
		if containerStatuses[i].Name == containerName {
			return containerStatuses[i], true
		}
	}
	return api.ContainerStatus{}, false
}

func waitForRunningContainer(ctx context.Context, client kubernetes.Interface, timeoutSeconds int, namespace, pod, container string) error {
	// kubeAPI: pods, watch, FF_KUBERNETES_HONOR_ENTRYPOINT=true,FF_USE_LEGACY_KUBERNETES_EXECUTION_STRATEGY=false
	watcher, err := client.CoreV1().Pods(namespace).Watch(ctx, metav1.ListOptions{
		FieldSelector:  "status.phase=Running,metadata.name=" + pod,
		TimeoutSeconds: new(int64(timeoutSeconds)),
	})
	if err != nil {
		return err
	}
	defer watcher.Stop()

	for event := range watcher.ResultChan() {
		pod, ok := event.Object.(*api.Pod)
		if !ok {
			return fmt.Errorf("event object is not a pod: %v", event.Object)
		}

		containerStatus, ok := getContainerStatus(pod.Status.ContainerStatuses, container)
		if !ok {
			return fmt.Errorf("container status for %q not found", container)
		}

		if terminated := containerStatus.State.Terminated; terminated != nil {
			if terminated.ExitCode != 0 {
				return fmt.Errorf("container %q terminated with non-zero status: %d", container, terminated.ExitCode)
			}
			return nil
		}

		if running := containerStatus.State.Running; running != nil {
			break
		}
	}

	return nil
}

func closeKubeClient(client kubernetes.Interface) {
	if client == nil {
		return
	}
	// kubeAPI: ignore
	rest, ok := client.CoreV1().RESTClient().(*restclient.RESTClient)
	if !ok || rest == nil || rest.Client == nil || rest.Client.Transport == nil {
		return
	}
	if transport, ok := rest.Client.Transport.(*http.Transport); ok {
		transport.CloseIdleConnections()
	}
}

func isRunning(pod *api.Pod, containers ...string) (bool, error) {
	switch pod.Status.Phase {
	case api.PodRunning:
		var readyCount int
		for _, c := range containers {
			for _, cs := range pod.Status.ContainerStatuses {
				if cs.Name == c && cs.Ready {
					readyCount++
				}
			}
		}

		return readyCount == len(containers), nil
	case api.PodSucceeded:
		return false, fmt.Errorf("pod already succeeded before it begins running")
	case api.PodFailed:
		return false, fmt.Errorf("pod status is failed")
	default:
		return false, nil
	}
}

type podPhaseResponse struct {
	done     bool
	phase    api.PodPhase
	err      error
	nodeName string
}

func getPodPhase(ctx context.Context, client kubernetes.Interface, pod *api.Pod, out io.Writer, printPodWarningEvents bool, sandboxCheck *sandboxCheckPacer, containers ...string) (pf podPhaseResponse) {
	// kubeAPI: pods, get
	pod, err := client.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
	if err != nil {
		return podPhaseResponse{done: true, phase: api.PodUnknown, err: err}
	}

	ready, err := isRunning(pod, containers...)
	if err != nil || ready {
		return podPhaseResponse{done: true, phase: pod.Status.Phase, err: err, nodeName: pod.Spec.NodeName}
	}

	containerStatuses := slices.Concat(pod.Status.ContainerStatuses, pod.Status.InitContainerStatuses)
	if err := watchers.CheckTerminalContainerErrors(containerStatuses); err != nil {
		return podPhaseResponse{done: true, phase: api.PodUnknown, err: err, nodeName: pod.Spec.NodeName}
	}

	if podUsesUserNamespaces(pod) && sandboxCheck.due(pod, time.Now()) {
		start := time.Now()
		listCtx, cancel := context.WithDeadline(ctx, sandboxCheck.deadline)
		err := checkPodSandboxUserNamespaceFailure(listCtx, client, pod)
		cancel()
		sandboxCheck.lastCheck = time.Now() // pace from when the LIST returns
		sandboxCheck.spent += sandboxCheck.lastCheck.Sub(start)
		if err != nil {
			return podPhaseResponse{done: true, phase: api.PodUnknown, err: err, nodeName: pod.Spec.NodeName}
		}
	}

	nodeName := cmp.Or(pod.Spec.NodeName, "<unknown>")

	_, _ = fmt.Fprintf(
		out,
		"Waiting for pod %s/%s to be running on the node %s, status is %s\n",
		pod.Namespace,
		pod.Name,
		nodeName,
		pod.Status.Phase,
	)

	if printPodWarningEvents {
		for _, condition := range pod.Status.Conditions {
			// skip conditions with no reason, these are typically expected pod conditions
			if condition.Reason == "" {
				continue
			}

			_, _ = fmt.Fprintf(
				out,
				"\t%s: %q\n",
				condition.Reason,
				condition.Message,
			)
		}
	}

	return podPhaseResponse{phase: pod.Status.Phase, nodeName: pod.Spec.NodeName}
}

// podUsesUserNamespaces reports whether the pod opted into a private Linux user
// namespace via `spec.hostUsers: false`.
func podUsesUserNamespaces(pod *api.Pod) bool {
	return pod.Spec.HostUsers != nil && !*pod.Spec.HostUsers
}

// userNamespaceSandboxFailures are FailedCreatePodSandBox message fragments that
// mean the runtime can never honour `spec.hostUsers: false`:
//   - kubelet rejects a runtime handler that doesn't advertise user namespaces.
//   - gVisor (runsc) cannot join the pinned user namespace (setns EINVAL from a
//     multithreaded process); reached on containerd >= 2.2.7, which advertises
//     user namespaces for non-runc runtimes.
var userNamespaceSandboxFailures = []string{
	"does not support user namespaces",
	"error setting namespace of type user",
}

// sandboxCheckInterval is how long a scheduled pod's sandbox must stay not ready
// before the first sandbox check, and the minimum gap between the end of one
// check and the start of the next. Healthy sandboxes are ready within seconds,
// so healthy pods never run the check.
const sandboxCheckInterval = 10 * time.Second

// sandboxCheckPacer paces checkPodSandboxUserNamespaceFailure, whose events LIST
// scans the whole namespace, across the polls of one waitForPodRunning call.
type sandboxCheckPacer struct {
	// lastCheck is when the last check returned, or when the pod was first
	// seen scheduled, so the first check runs one interval after scheduling.
	lastCheck time.Time
	// deadline is when poll_timeout runs out. No check starts after it, and a
	// running check is cut off at it.
	deadline time.Time
	// spent is the total time the checks took. waitForPodRunning charges it
	// against its poll attempts so the checks don't stretch poll_timeout.
	spent time.Duration
}

func (p *sandboxCheckPacer) due(pod *api.Pod, now time.Time) bool {
	if p == nil || pod.Spec.NodeName == "" || !now.Before(p.deadline) {
		return false
	}
	if p.lastCheck.IsZero() {
		p.lastCheck = now // runner clock: no skew against condition timestamps
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == api.PodReadyToStartContainers && c.Status == api.ConditionTrue {
			return false // the sandbox exists, so it can no longer fail
		}
	}
	return now.Sub(p.lastCheck) >= sandboxCheckInterval
}

// chargeAttempts returns the poll attempts the checks' time has used since the
// last call. A poll that runs the check takes up to 30s but counts as one
// attempt, so without the charge the wait runs several times past poll_timeout.
func (p *sandboxCheckPacer) chargeAttempts(pollInterval int) int {
	if p == nil {
		return 0
	}
	interval := time.Duration(pollInterval) * time.Second
	n := int(p.spent / interval)
	p.spent %= interval
	return n
}

// checkPodSandboxUserNamespaceFailure detects a runtime that cannot create a pod
// sandbox with `spec.hostUsers: false`.
func checkPodSandboxUserNamespaceFailure(ctx context.Context, client kubernetes.Interface, pod *api.Pod) error {
	// The field selector is not indexed: on a namespace with many events the
	// LIST can run to the API server's 60s timeout. Only overdue pods wait on it.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	//nolint:gocritic
	// kubeAPI: events, list, hostUsers=false
	events, err := client.CoreV1().Events(pod.Namespace).List(ctx, metav1.ListOptions{
		FieldSelector: fmt.Sprintf("involvedObject.name=%s,type=%s", pod.Name, k8sEventWarningType),
	})
	if err != nil {
		logrus.WithError(err).
			WithField("pod", pod.Namespace+"/"+pod.Name).
			Debugln("Error retrieving events list for the pod sandbox check")
		return nil
	}

	for _, event := range events.Items {
		if event.Reason != "FailedCreatePodSandBox" {
			continue
		}
		if slices.ContainsFunc(userNamespaceSandboxFailures, func(s string) bool {
			return strings.Contains(event.Message, s)
		}) {
			return &common.BuildError{
				Inner:         fmt.Errorf("pod sandbox creation failed: %s", event.Message),
				FailureReason: common.ConfigurationError,
			}
		}
	}

	return nil
}

func triggerPodPhaseCheck(ctx context.Context, c kubernetes.Interface, pod *api.Pod, out io.Writer, printPodWarningEvents bool, sandboxCheck *sandboxCheckPacer, containers ...string) <-chan podPhaseResponse {
	// Buffered: waitForPodRunning stops reading when its context is done.
	errc := make(chan podPhaseResponse, 1)
	go func() {
		defer close(errc)
		errc <- getPodPhase(ctx, c, pod, out, printPodWarningEvents, sandboxCheck, containers...)
	}()
	return errc
}

// waitForPodRunning will use client c to detect when pod reaches the PodRunning
// state. It returns the final PodPhase once either PodRunning, PodSucceeded or
// PodFailed has been reached. In the case of PodRunning, it will also wait until
// all containers within the pod are also Ready.
// It returns error if the call to retrieve pod details fails or the timeout is
// reached.
// The timeout and polling values are configurable through KubernetesConfig
// parameters.
// The containers parameter is optional and can be used to wait for a specific containers' readiness
//
//nolint:gocognit
func waitForPodRunning(
	ctx context.Context,
	c kubernetes.Interface,
	pod *api.Pod,
	out io.Writer,
	config *common.KubernetesConfig,
	onScheduled func(nodeName string),
	containers ...string,
) (api.PodPhase, error) {
	pollInterval := config.GetPollInterval()
	pollAttempts := config.GetPollAttempts()
	var lastPhase api.PodPhase
	var printedNode string
	var sandboxCheck *sandboxCheckPacer
	if podUsesUserNamespaces(pod) {
		pollTimeout := time.Duration(config.GetPollTimeout()) * time.Second
		sandboxCheck = &sandboxCheckPacer{deadline: time.Now().Add(pollTimeout)}
	}
	for i := 0; i <= pollAttempts; i++ {
		if i += sandboxCheck.chargeAttempts(pollInterval); i > pollAttempts {
			break
		}
		select {
		case r := <-triggerPodPhaseCheck(ctx, c, pod, out, config.GetPrintPodWarningEvents(), sandboxCheck, containers...):
			if r.nodeName != "" && onScheduled != nil {
				onScheduled(r.nodeName)
				onScheduled = nil
			}
			if !r.done {
				lastPhase = r.phase
				printedNode = r.nodeName
				time.Sleep(time.Duration(pollInterval) * time.Second)
				continue
			}
			// No "Waiting for pod" line had the node: scheduled and ready or failed between two polls.
			if r.nodeName != "" && r.nodeName != printedNode {
				_, _ = fmt.Fprintf(out, "Pod %s/%s was scheduled on the node %s\n", pod.Namespace, pod.Name, r.nodeName)
			}
			return r.phase, r.err
		case <-ctx.Done():
			return api.PodUnknown, ctx.Err()
		}
	}
	if lastPhase == "" {
		lastPhase = api.PodUnknown
	}
	return api.PodUnknown, fmt.Errorf("timed out waiting for pod to start (last phase: %s)", lastPhase)
}

func getPodLog(ctx context.Context, client kubernetes.Interface, pod *api.Pod) error {
	count := int64(10)
	podLogOptions := api.PodLogOptions{
		// Every job pod has a build container.
		// Concrete (native steps) pods have no helper container.
		Container: buildContainerName,
		Follow:    false,
		TailLines: &count,
	}

	//nolint:gocritic
	// kubeAPI: pods/log, get, FF_WAIT_FOR_POD_TO_BE_REACHABLE=true
	req := client.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &podLogOptions)
	podLogs, err := req.Stream(ctx)
	if err != nil {
		return fmt.Errorf("failed to open log stream for %s: %w", pod.Name, err)
	}
	defer podLogs.Close()

	return nil
}

func triggerPodReachableCheck(ctx context.Context, c kubernetes.Interface, pod *api.Pod) <-chan error {
	errc := make(chan error)
	go func() {
		defer close(errc)
		errc <- getPodLog(ctx, c, pod)
	}()
	return errc
}

func WaitForPodReachable(
	ctx context.Context,
	c kubernetes.Interface,
	pod *api.Pod,
	config *common.KubernetesConfig,
) error {
	pollInterval := config.GetPollInterval()
	pollAttempts := config.GetPollAttempts()
	for i := 0; i <= pollAttempts; i++ {
		select {
		case r := <-triggerPodReachableCheck(ctx, c, pod):
			if r != nil {
				time.Sleep(time.Duration(pollInterval) * time.Second)
				continue
			}

			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return errors.New("timed out waiting for pod to become attachable")
}

// limits takes a string representing CPU, memory and ephemeralStorage limits,
// and returns a ResourceList with appropriately scaled Quantity
// values for Kubernetes. This allows users to write "500m" for CPU,
// "50Mi" for memory and "1Gi" for ephemeral storage (etc.)
func createResourceList(cpu, memory, ephemeralStorage string) (api.ResourceList, error) {
	var rCPU, rMem, rStor resource.Quantity
	var err error

	parse := func(s string) (resource.Quantity, error) {
		var q resource.Quantity
		if s == "" {
			return q, nil
		}
		if q, err = resource.ParseQuantity(s); err != nil {
			return q, err
		}
		return q, nil
	}

	if rCPU, err = parse(cpu); err != nil {
		return api.ResourceList{}, &resourceQuantityError{resource: "cpu", value: cpu, inner: err}
	}

	if rMem, err = parse(memory); err != nil {
		return api.ResourceList{}, &resourceQuantityError{resource: "memory", value: memory, inner: err}
	}

	if rStor, err = parse(ephemeralStorage); err != nil {
		return api.ResourceList{}, &resourceQuantityError{
			resource: "ephemeralStorage",
			value:    ephemeralStorage,
			inner:    err,
		}
	}

	l := make(api.ResourceList)

	q := resource.Quantity{}
	if rCPU != q {
		l[api.ResourceCPU] = rCPU
	}
	if rMem != q {
		l[api.ResourceMemory] = rMem
	}
	if rStor != q {
		l[api.ResourceEphemeralStorage] = rStor
	}

	return l, nil
}

// buildVariables converts a spec.Variables into a list of
// kubernetes EnvVar objects
// The order of keys is preserved, but duplicate elements (with the same name/key) will be deduped, the last one in
// the list wins.
func buildVariables(bv spec.Variables) []api.EnvVar {
	idx := map[string]int{}
	envs := make([]api.EnvVar, 0, len(bv))

	i := 0
	for _, b := range bv {
		// For file-type secrets, substitute the path to the secret
		// for the secret value.
		if b.File {
			b.Value = bv.Get(b.Key)
		}
		e := api.EnvVar{
			Name: b.Key,
			// Escape "$" as "$$" so Kubernetes does not apply $(VAR_NAME) substitution
			// to the value before it reaches the container. Kubernetes treats "$$" as a
			// literal "$". See: https://kubernetes.io/docs/tasks/inject-data-application/define-interdependent-environment-variables/
			Value: strings.ReplaceAll(b.Value, "$", "$$"),
		}
		if j, ok := idx[e.Name]; ok {
			envs[j] = e
			continue
		}

		envs = append(envs, e)
		idx[e.Name] = i
		i++
	}

	return slices.Clip(envs)
}

// Sanitize labels to match Kubernetes restrictions from https://kubernetes.io/
// /docs/concepts/overview/working-with-objects/labels/#syntax-and-character-set
//
//nolint:gocognit
func sanitizeLabel(value string) string {
	mapFn := func(r rune) rune {
		if r >= 'a' && r <= 'z' ||
			r >= 'A' && r <= 'Z' ||
			r >= '0' && r <= '9' ||
			r == '-' || r == '_' || r == '.' {
			return r
		}
		return '_'
	}

	// only alphanumerics, dashes (-), underscores (_), dots (.) are valid
	value = strings.Map(mapFn, value)

	// must start/end with alphanumerics only
	value = strings.Trim(value, "-_.")

	// length must be <= 63 characters
	if len(value) > 63 {
		value = value[:63]
	}

	// trim again if required after shortening
	return strings.Trim(value, "-_.")
}
