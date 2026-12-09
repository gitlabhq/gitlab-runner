//go:build !integration

package kubernetes

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	api "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	runtimeserializer "k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	testclient "k8s.io/client-go/kubernetes/fake"
	restclient "k8s.io/client-go/rest"
	"k8s.io/client-go/rest/fake"
	k8stesting "k8s.io/client-go/testing"

	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
)

func TestGetKubeClientConfig(t *testing.T) {
	originalInClusterConfig := inClusterConfig
	originalDefaultKubectlConfig := defaultKubectlConfig
	defer func() {
		inClusterConfig = originalInClusterConfig
		defaultKubectlConfig = originalDefaultKubectlConfig
	}()

	completeConfig := &restclient.Config{
		Host:        "host",
		BearerToken: "token",
		TLSClientConfig: restclient.TLSClientConfig{
			CAFile: "ca",
		},
		UserAgent: common.AppVersion.UserAgent(),
	}

	noConfigAvailable := func(_ *common.KubernetesConfig) (*restclient.Config, error) {
		return nil, fmt.Errorf("config not available")
	}

	aConfig := func(_ *common.KubernetesConfig) (*restclient.Config, error) {
		config := *completeConfig
		return &config, nil
	}

	tests := []struct {
		name                 string
		config               *common.KubernetesConfig
		overwrites           *overwrites
		inClusterConfig      kubeConfigProvider
		defaultKubectlConfig kubeConfigProvider
		error                bool
		expected             *restclient.Config
	}{
		{
			name: "Incomplete cert based auth outside cluster",
			config: &common.KubernetesConfig{
				Host:     "host",
				CertFile: "test",
			},
			inClusterConfig:      noConfigAvailable,
			defaultKubectlConfig: noConfigAvailable,
			overwrites:           &overwrites{},
			error:                true,
		},
		{
			name: "Complete cert based auth take precedence over in cluster config",
			config: &common.KubernetesConfig{
				CertFile: "crt",
				KeyFile:  "key",
				CAFile:   "ca",
				Host:     "another_host",
			},
			overwrites:           &overwrites{},
			inClusterConfig:      aConfig,
			defaultKubectlConfig: aConfig,
			expected: &restclient.Config{
				Host: "another_host",
				TLSClientConfig: restclient.TLSClientConfig{
					CertFile: "crt",
					KeyFile:  "key",
					CAFile:   "ca",
				},
				UserAgent: common.AppVersion.UserAgent(),
			},
		},
		{
			name: "User provided configuration take precedence",
			config: &common.KubernetesConfig{
				Host:   "another_host",
				CAFile: "ca",
			},
			overwrites: &overwrites{
				bearerToken: "another_token",
			},
			inClusterConfig:      aConfig,
			defaultKubectlConfig: aConfig,
			expected: &restclient.Config{
				Host:        "another_host",
				BearerToken: "another_token",
				TLSClientConfig: restclient.TLSClientConfig{
					CAFile: "ca",
				},
				UserAgent: common.AppVersion.UserAgent(),
			},
		},
		{
			name:                 "InCluster config",
			config:               &common.KubernetesConfig{},
			overwrites:           &overwrites{},
			inClusterConfig:      aConfig,
			defaultKubectlConfig: noConfigAvailable,
			expected:             completeConfig,
		},
		{
			name:                 "Default cluster config",
			config:               &common.KubernetesConfig{},
			overwrites:           &overwrites{},
			inClusterConfig:      noConfigAvailable,
			defaultKubectlConfig: aConfig,
			expected:             completeConfig,
		},
		{
			name:   "Overwrites works also in cluster",
			config: &common.KubernetesConfig{},
			overwrites: &overwrites{
				bearerToken: "bearerToken",
			},
			inClusterConfig:      aConfig,
			defaultKubectlConfig: noConfigAvailable,
			expected: &restclient.Config{
				Host:        "host",
				BearerToken: "bearerToken",
				TLSClientConfig: restclient.TLSClientConfig{
					CAFile: "ca",
				},
				UserAgent: common.AppVersion.UserAgent(),
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			inClusterConfig = test.inClusterConfig
			defaultKubectlConfig = test.defaultKubectlConfig

			rcConf, err := getKubeClientConfig(test.config, test.overwrites)

			if test.error {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, test.expected, rcConf)
		})
	}
}

func TestWaitForPodRunning(t *testing.T) {
	version, codec := testVersionAndCodec()
	retries := 0
	sandboxNotReady := []api.PodCondition{{Type: api.PodReadyToStartContainers, Status: api.ConditionFalse}}
	userNSPod := &api.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "test-ns"},
		Spec:       api.PodSpec{HostUsers: new(false)},
	}
	// userNSPodPolls answers each poll with a scheduled hostUsers=false pod,
	// changed by mutate, that is running from poll runningFrom. Polls run
	// every 3s and the sandbox check is due from 10s after scheduling.
	userNSPodPolls := func(runningFrom int, mutate func(*api.Pod)) func(*http.Request) (*http.Response, error) {
		return func(*http.Request) (*http.Response, error) {
			pod := userNSPod.DeepCopy()
			pod.Spec.NodeName = "node-1"
			pod.Status = api.PodStatus{Phase: api.PodPending, Conditions: slices.Clone(sandboxNotReady)}
			mutate(pod)
			if retries >= runningFrom {
				pod.Status = api.PodStatus{Phase: api.PodRunning, ContainerStatuses: []api.ContainerStatus{{Ready: true}}}
			}
			retries++
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       objBody(codec, pod),
				Header:     map[string][]string{common.ContentType: {"application/json"}},
			}, nil
		}
	}
	plainPod := &api.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "test-ns"}}
	podPolls := func(scheduledFrom, runningFrom int, mutate func(*api.Pod)) func(*http.Request) (*http.Response, error) {
		return func(*http.Request) (*http.Response, error) {
			pod := plainPod.DeepCopy()
			pod.Status.Phase = api.PodPending
			if retries >= scheduledFrom {
				pod.Spec.NodeName = "node-1"
				mutate(pod)
			}
			if retries >= runningFrom {
				pod.Status = api.PodStatus{Phase: api.PodRunning, ContainerStatuses: []api.ContainerStatus{{Ready: true}}}
			}
			retries++
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       objBody(codec, pod),
				Header:     map[string][]string{common.ContentType: {"application/json"}},
			}, nil
		}
	}

	tests := []struct {
		Name              string
		Pod               *api.Pod
		Config            *common.KubernetesConfig
		ClientFunc        func(*http.Request) (*http.Response, error)
		Events            *api.EventList
		PodEndPhase       api.PodPhase
		Retries           int
		Error             bool
		ExactRetries      bool
		ExpectContains    []string
		ExpectNotContains []string
		ExpectOutput      string
		VerifyError       func(t *testing.T, err error)
		// ExpectNoEventsList asserts the namespace-wide events LIST was never
		// issued. That scan filters on an unindexed field, so the API server
		// reads the namespace's entire events collection for it; not issuing it
		// is the behaviour under test, and no assertion on phase or error can
		// detect it firing.
		ExpectNoEventsList bool
		ExpectEventsList   bool
		EventsListHangs    bool // the events LIST blocks until cancelled
		// MaxWait, when set, bounds how long waitForPodRunning may take.
		MaxWait time.Duration
	}{
		{
			Name: "ensure function retries until ready",
			Pod: &api.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "test-ns",
				},
			},
			Config: &common.KubernetesConfig{},
			ClientFunc: func(req *http.Request) (*http.Response, error) {
				switch p, m := req.URL.Path, req.Method; {
				case p == "/api/"+version+"/namespaces/test-ns/pods/test-pod" && m == http.MethodGet:
					pod := &api.Pod{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-pod",
							Namespace: "test-ns",
						},
						Status: api.PodStatus{
							Phase: api.PodPending,
						},
					}

					if retries > 1 {
						pod.Status.Phase = api.PodRunning
						pod.Status.ContainerStatuses = []api.ContainerStatus{
							{
								Ready: false,
							},
						}
					}

					if retries > 2 {
						pod.Status.ContainerStatuses = []api.ContainerStatus{
							{
								Ready: true,
							},
						}
					}

					retries++
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       objBody(codec, pod),
						Header:     map[string][]string{common.ContentType: {"application/json"}},
					}, nil
				default:
					// Ensures no GET is performed when deleting by name
					t.Errorf("unexpected request: %s %#v\n%#v", req.Method, req.URL, req)
					return nil, fmt.Errorf("unexpected request")
				}
			},
			PodEndPhase:       api.PodRunning,
			Retries:           2,
			ExpectNotContains: []string{"was scheduled on the node"},
		},
		{
			Name:        "ensure the node is printed for a pod scheduled and ready between two polls",
			Pod:         plainPod,
			Config:      &common.KubernetesConfig{},
			ClientFunc:  podPolls(1, 1, func(*api.Pod) {}),
			PodEndPhase: api.PodRunning,
			ExpectOutput: "Waiting for pod test-ns/test-pod to be running on the node <unknown>, status is Pending\n" +
				"Pod test-ns/test-pod was scheduled on the node node-1\n",
		},
		{
			Name:         "ensure the node is printed for a pod ready at the first poll",
			Pod:          plainPod,
			Config:       &common.KubernetesConfig{},
			ClientFunc:   podPolls(0, 0, func(*api.Pod) {}),
			PodEndPhase:  api.PodRunning,
			ExpectOutput: "Pod test-ns/test-pod was scheduled on the node node-1\n",
		},
		{
			Name:         "ensure the node is printed once",
			Pod:          plainPod,
			Config:       &common.KubernetesConfig{},
			ClientFunc:   podPolls(0, 1, func(*api.Pod) {}),
			PodEndPhase:  api.PodRunning,
			ExpectOutput: "Waiting for pod test-ns/test-pod to be running on the node node-1, status is Pending\n",
		},
		{
			Name:   "ensure the node is printed for a pod scheduled and failed between two polls",
			Pod:    plainPod,
			Config: &common.KubernetesConfig{},
			ClientFunc: podPolls(1, math.MaxInt, func(pod *api.Pod) {
				pod.Status.Phase = api.PodFailed
			}),
			PodEndPhase: api.PodFailed,
			Error:       true,
			ExpectOutput: "Waiting for pod test-ns/test-pod to be running on the node <unknown>, status is Pending\n" +
				"Pod test-ns/test-pod was scheduled on the node node-1\n",
		},
		{
			Name:   "ensure the node is printed for a pod whose image pull failed at the first poll",
			Pod:    plainPod,
			Config: &common.KubernetesConfig{},
			ClientFunc: podPolls(0, math.MaxInt, func(pod *api.Pod) {
				waiting := &api.ContainerStateWaiting{Reason: "ErrImagePull"}
				pod.Status.ContainerStatuses = []api.ContainerStatus{{State: api.ContainerState{Waiting: waiting}}}
			}),
			PodEndPhase:  api.PodUnknown,
			Error:        true,
			ExpectOutput: "Pod test-ns/test-pod was scheduled on the node node-1\n",
		},
		{
			Name: "ensure function errors if pod already succeeded",
			Pod: &api.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "test-ns",
				},
			},
			Config: &common.KubernetesConfig{},
			ClientFunc: func(req *http.Request) (*http.Response, error) {
				switch p, m := req.URL.Path, req.Method; {
				case p == "/api/"+version+"/namespaces/test-ns/pods/test-pod" && m == http.MethodGet:
					pod := &api.Pod{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-pod",
							Namespace: "test-ns",
						},
						Status: api.PodStatus{
							Phase: api.PodSucceeded,
						},
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       objBody(codec, pod),
						Header:     map[string][]string{common.ContentType: {"application/json"}},
					}, nil
				default:
					// Ensures no GET is performed when deleting by name
					t.Errorf("unexpected request: %s %#v\n%#v", req.Method, req.URL, req)
					return nil, fmt.Errorf("unexpected request")
				}
			},
			Error:       true,
			PodEndPhase: api.PodSucceeded,
		},
		{
			Name: "ensure function returns error if pod unknown",
			Pod: &api.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "test-ns",
				},
			},
			Config: &common.KubernetesConfig{},
			ClientFunc: func(req *http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("error getting pod")
			},
			PodEndPhase: api.PodUnknown,
			Error:       true,
		},
		{
			Name: "ensure poll parameters work correctly",
			Pod: &api.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "test-ns",
				},
			},
			// Will result in 3 attempts at 0, 3, and 6 seconds
			Config: &common.KubernetesConfig{
				PollInterval: 0, // Should get changed to default of 3 by GetPollInterval()
				PollTimeout:  6,
			},
			ClientFunc: func(req *http.Request) (*http.Response, error) {
				switch p, m := req.URL.Path, req.Method; {
				case p == "/api/"+version+"/namespaces/test-ns/pods/test-pod" && m == http.MethodGet:
					pod := &api.Pod{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-pod",
							Namespace: "test-ns",
						},
					}
					if retries > 3 {
						t.Errorf("Too many retries for the given poll parameters. (Expected 3)")
					}
					retries++
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       objBody(codec, pod),
						Header:     map[string][]string{common.ContentType: {"application/json"}},
					}, nil
				default:
					// Ensures no GET is performed when deleting by name
					t.Errorf("unexpected request: %s %#v\n%#v", req.Method, req.URL, req)
					return nil, fmt.Errorf("unexpected request")
				}
			},
			PodEndPhase:  api.PodUnknown,
			Retries:      3,
			Error:        true,
			ExactRetries: true,
		},
		{
			Name: "ensure pod condition warnings are printed when print_pod_warning_events is enabled by default",
			Pod: &api.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "test-ns",
				},
			},
			Config: &common.KubernetesConfig{},
			ClientFunc: func(req *http.Request) (*http.Response, error) {
				switch p, m := req.URL.Path, req.Method; {
				case p == "/api/"+version+"/namespaces/test-ns/pods/test-pod" && m == http.MethodGet:
					pod := &api.Pod{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-pod",
							Namespace: "test-ns",
						},
						Status: api.PodStatus{
							Phase: api.PodPending,
							Conditions: []api.PodCondition{
								{
									Reason:  "Unschedulable",
									Message: "0/3 nodes are available: 3 Insufficient cpu.",
								},
							},
						},
					}

					if retries > 0 {
						pod.Status.Phase = api.PodRunning
						pod.Status.Conditions = nil
						pod.Status.ContainerStatuses = []api.ContainerStatus{
							{Ready: true},
						}
					}

					retries++
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       objBody(codec, pod),
						Header:     map[string][]string{common.ContentType: {"application/json"}},
					}, nil
				default:
					t.Errorf("unexpected request: %s %#v\n%#v", req.Method, req.URL, req)
					return nil, fmt.Errorf("unexpected request")
				}
			},
			PodEndPhase: api.PodRunning,
			Retries:     1,
			ExpectContains: []string{
				`Unschedulable: "0/3 nodes are available: 3 Insufficient cpu."`,
			},
		},
		{
			Name: "ensure pod condition warnings are suppressed when print_pod_warning_events is disabled",
			Pod: &api.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "test-ns",
				},
			},
			Config: &common.KubernetesConfig{
				PrintPodWarningEvents: new(bool),
			},
			ClientFunc: func(req *http.Request) (*http.Response, error) {
				switch p, m := req.URL.Path, req.Method; {
				case p == "/api/"+version+"/namespaces/test-ns/pods/test-pod" && m == http.MethodGet:
					pod := &api.Pod{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-pod",
							Namespace: "test-ns",
						},
						Status: api.PodStatus{
							Phase: api.PodPending,
							Conditions: []api.PodCondition{
								{
									Reason:  "Unschedulable",
									Message: "0/3 nodes are available: 3 Insufficient cpu.",
								},
							},
						},
					}

					if retries > 0 {
						pod.Status.Phase = api.PodRunning
						pod.Status.Conditions = nil
						pod.Status.ContainerStatuses = []api.ContainerStatus{
							{Ready: true},
						}
					}

					retries++
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       objBody(codec, pod),
						Header:     map[string][]string{common.ContentType: {"application/json"}},
					}, nil
				default:
					t.Errorf("unexpected request: %s %#v\n%#v", req.Method, req.URL, req)
					return nil, fmt.Errorf("unexpected request")
				}
			},
			PodEndPhase: api.PodRunning,
			Retries:     1,
			ExpectNotContains: []string{
				"Unschedulable",
			},
		},
		{
			Name: "ensure fast-fail when runtime does not support user namespaces",
			Pod: &api.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "test-ns",
				},
				Spec: api.PodSpec{HostUsers: new(false)},
			},
			Config: &common.KubernetesConfig{},
			ClientFunc: func(req *http.Request) (*http.Response, error) {
				switch p, m := req.URL.Path, req.Method; {
				case p == "/api/"+version+"/namespaces/test-ns/pods/test-pod" && m == http.MethodGet:
					pod := &api.Pod{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-pod",
							Namespace: "test-ns",
						},
						// The sandbox check only runs for a pod that opted into a
						// private user namespace, which is the only pod a runtime
						// can reject for lacking user namespace support.
						Spec: api.PodSpec{
							HostUsers: new(false),
							NodeName:  "node-1",
						},
						Status: api.PodStatus{
							Phase:      api.PodPending,
							Conditions: sandboxNotReady,
						},
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       objBody(codec, pod),
						Header:     map[string][]string{common.ContentType: {"application/json"}},
					}, nil
				default:
					t.Errorf("unexpected request: %s %#v\n%#v", req.Method, req.URL, req)
					return nil, fmt.Errorf("unexpected request")
				}
			},
			Events: &api.EventList{
				Items: []api.Event{
					{
						Reason:  "FailedCreatePodSandBox",
						Message: "Failed to create pod sandbox: can't set `spec.hostUsers: false`, RuntimeClass handler \"kata-qemu\" does not support user namespaces",
					},
				},
			},
			PodEndPhase: api.PodUnknown,
			Error:       true,
			VerifyError: func(t *testing.T, err error) {
				var buildErr *common.BuildError
				if !errors.As(err, &buildErr) {
					t.Fatalf("expected a *common.BuildError, got: %T (%v)", err, err)
				}
				if buildErr.FailureReason != common.ConfigurationError {
					t.Errorf("expected FailureReason %q, got %q", common.ConfigurationError, buildErr.FailureReason)
				}
				if !strings.Contains(err.Error(), "does not support user namespaces") {
					t.Errorf("expected error to mention user namespaces, got: %s", err.Error())
				}
			},
		},
		{
			Name: "ensure fast-fail when runtime fails to join the pod user namespace",
			Pod: &api.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "test-ns",
				},
				Spec: api.PodSpec{HostUsers: new(false)},
			},
			Config: &common.KubernetesConfig{},
			ClientFunc: func(req *http.Request) (*http.Response, error) {
				switch p, m := req.URL.Path, req.Method; {
				case p == "/api/"+version+"/namespaces/test-ns/pods/test-pod" && m == http.MethodGet:
					pod := &api.Pod{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-pod",
							Namespace: "test-ns",
						},
						Spec: api.PodSpec{
							HostUsers: new(false),
							NodeName:  "node-1",
						},
						Status: api.PodStatus{
							Phase:      api.PodPending,
							Conditions: sandboxNotReady,
						},
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       objBody(codec, pod),
						Header:     map[string][]string{common.ContentType: {"application/json"}},
					}, nil
				default:
					t.Errorf("unexpected request: %s %#v\n%#v", req.Method, req.URL, req)
					return nil, fmt.Errorf("unexpected request")
				}
			},
			Events: &api.EventList{
				Items: []api.Event{
					{
						Reason:  "FailedCreatePodSandBox",
						Message: "Failed to create pod sandbox: rpc error: code = Unknown desc = failed to start sandbox \"70a1146188fb20688275a0a80d36b0ae739111c87aaa1a04dc13142da74c21c7\": failed to create containerd task: failed to create shim task: OCI runtime create failed: creating container: cannot create gofer process: gofer: error setting namespace of type user and path \"/run/containerd/io.containerd.grpc.v1.cri/sandboxes/70a1146188fb20688275a0a80d36b0ae739111c87aaa1a04dc13142da74c21c7/pinned-namespaces/user\": invalid argument",
					},
				},
			},
			PodEndPhase: api.PodUnknown,
			Error:       true,
			VerifyError: func(t *testing.T, err error) {
				var buildErr *common.BuildError
				if !errors.As(err, &buildErr) {
					t.Fatalf("expected a *common.BuildError, got: %T (%v)", err, err)
				}
				if buildErr.FailureReason != common.ConfigurationError {
					t.Errorf("expected FailureReason %q, got %q", common.ConfigurationError, buildErr.FailureReason)
				}
				if !strings.Contains(err.Error(), "error setting namespace of type user") {
					t.Errorf("expected error to mention the user namespace join failure, got: %s", err.Error())
				}
			},
		},
		{
			// The sandbox check is gated on the pod's `hostUsers: false`, not on
			// print_pod_warning_events. Without this case, restoring the old
			// `printPodWarningEvents &&` guard would not fail any test.
			Name: "ensure fast-fail on user namespaces when print_pod_warning_events is disabled",
			Pod: &api.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "test-ns",
				},
				Spec: api.PodSpec{HostUsers: new(false)},
			},
			Config: &common.KubernetesConfig{
				PrintPodWarningEvents: new(bool),
			},
			ClientFunc: func(req *http.Request) (*http.Response, error) {
				switch p, m := req.URL.Path, req.Method; {
				case p == "/api/"+version+"/namespaces/test-ns/pods/test-pod" && m == http.MethodGet:
					pod := &api.Pod{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-pod",
							Namespace: "test-ns",
						},
						Spec: api.PodSpec{
							HostUsers: new(false),
							NodeName:  "node-1",
						},
						Status: api.PodStatus{
							Phase:      api.PodPending,
							Conditions: sandboxNotReady,
						},
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       objBody(codec, pod),
						Header:     map[string][]string{common.ContentType: {"application/json"}},
					}, nil
				default:
					t.Errorf("unexpected request: %s %#v\n%#v", req.Method, req.URL, req)
					return nil, fmt.Errorf("unexpected request")
				}
			},
			Events: &api.EventList{
				Items: []api.Event{
					{
						Reason:  "FailedCreatePodSandBox",
						Message: "Failed to create pod sandbox: can't set `spec.hostUsers: false`, RuntimeClass handler \"kata-qemu\" does not support user namespaces",
					},
				},
			},
			PodEndPhase: api.PodUnknown,
			Error:       true,
			VerifyError: func(t *testing.T, err error) {
				var buildErr *common.BuildError
				if !errors.As(err, &buildErr) {
					t.Fatalf("expected a *common.BuildError, got: %T (%v)", err, err)
				}
				if buildErr.FailureReason != common.ConfigurationError {
					t.Errorf("expected FailureReason %q, got %q", common.ConfigurationError, buildErr.FailureReason)
				}
				if !strings.Contains(err.Error(), "does not support user namespaces") {
					t.Errorf("expected error to mention user namespaces, got: %s", err.Error())
				}
			},
		},
		{
			Name: "ensure no events LIST for a pod that does not use user namespaces",
			Pod: &api.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "test-ns",
				},
			},
			Config: &common.KubernetesConfig{},
			ClientFunc: func(req *http.Request) (*http.Response, error) {
				switch p, m := req.URL.Path, req.Method; {
				case p == "/api/"+version+"/namespaces/test-ns/pods/test-pod" && m == http.MethodGet:
					pod := &api.Pod{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-pod",
							Namespace: "test-ns",
						},
						// HostUsers deliberately unset.
						Status: api.PodStatus{
							Phase: api.PodPending,
						},
					}

					if retries > 0 {
						pod.Status.Phase = api.PodRunning
						pod.Status.ContainerStatuses = []api.ContainerStatus{
							{Ready: true},
						}
					}

					retries++
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       objBody(codec, pod),
						Header:     map[string][]string{common.ContentType: {"application/json"}},
					}, nil
				default:
					t.Errorf("unexpected request: %s %#v\n%#v", req.Method, req.URL, req)
					return nil, fmt.Errorf("unexpected request")
				}
			},
			// Seeded, and must still never be fetched.
			Events: &api.EventList{
				Items: []api.Event{
					{
						Reason:  "FailedCreatePodSandBox",
						Message: "Failed to create pod sandbox: can't set `spec.hostUsers: false`, RuntimeClass handler \"kata-qemu\" does not support user namespaces",
					},
				},
			},
			PodEndPhase:        api.PodRunning,
			Retries:            1,
			ExpectNoEventsList: true,
		},
		{
			Name: "ensure no fast-fail on unrelated or transient FailedCreatePodSandBox events",
			Pod: &api.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "test-ns",
				},
				Spec: api.PodSpec{HostUsers: new(false)},
			},
			Config: &common.KubernetesConfig{},
			ClientFunc: func(req *http.Request) (*http.Response, error) {
				switch p, m := req.URL.Path, req.Method; {
				case p == "/api/"+version+"/namespaces/test-ns/pods/test-pod" && m == http.MethodGet:
					pod := &api.Pod{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-pod",
							Namespace: "test-ns",
						},
						Spec: api.PodSpec{
							HostUsers: new(false),
							NodeName:  "node-1",
						},
						Status: api.PodStatus{
							Phase:      api.PodPending,
							Conditions: sandboxNotReady,
						},
					}

					if retries > 4 { // pending until after the check at t=12s
						pod.Status.Phase = api.PodRunning
						pod.Status.ContainerStatuses = []api.ContainerStatus{
							{Ready: true},
						}
					}

					retries++
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       objBody(codec, pod),
						Header:     map[string][]string{common.ContentType: {"application/json"}},
					}, nil
				default:
					t.Errorf("unexpected request: %s %#v\n%#v", req.Method, req.URL, req)
					return nil, fmt.Errorf("unexpected request")
				}
			},
			// Same Reason as the fast-fail case, but a transient-CNI-style message
			// that kubelet is expected to retry and recover from on its own.
			Events: &api.EventList{
				Items: []api.Event{
					{
						Reason:  "FailedCreatePodSandBox",
						Message: "Failed to create pod sandbox: no IP addresses available in range",
					},
				},
			},
			PodEndPhase:      api.PodRunning,
			Retries:          1,
			ExpectEventsList: true,
		},
		{
			Name:   "ensure no events LIST once the pod's sandbox is ready, however long it pends",
			Pod:    userNSPod,
			Config: &common.KubernetesConfig{},
			ClientFunc: userNSPodPolls(60, func(pod *api.Pod) {
				if retries > 0 {
					pod.Status.Conditions[0].Status = api.ConditionTrue
				}
			}),
			PodEndPhase:        api.PodRunning,
			ExpectNoEventsList: true,
		},
		{
			Name:               "ensure no events LIST for an unscheduled pod",
			Pod:                userNSPod,
			Config:             &common.KubernetesConfig{},
			ClientFunc:         userNSPodPolls(60, func(pod *api.Pod) { pod.Spec.NodeName = "" }),
			PodEndPhase:        api.PodRunning,
			ExpectNoEventsList: true,
		},
		{
			// The LIST at t=12s is cut off at t=42s and the wait goes on. The
			// next LIST waits 10s from then (t=54s), not from when the first
			// one started, which would be the next poll at t=45s.
			Name:             "ensure a hanging events LIST is bounded and paced from its end",
			Pod:              userNSPod,
			Config:           &common.KubernetesConfig{},
			ClientFunc:       userNSPodPolls(10, func(*api.Pod) {}),
			EventsListHangs:  true,
			PodEndPhase:      api.PodRunning,
			ExpectEventsList: true,
		},
		{
			// Each poll that runs the LIST counts as one attempt but takes up
			// to 30s, so unless its time is charged as attempts the 61 attempts
			// take ~10m.
			Name:             "ensure a hanging events LIST does not stretch the wait past poll_timeout",
			Pod:              userNSPod,
			Config:           &common.KubernetesConfig{},
			ClientFunc:       userNSPodPolls(math.MaxInt, func(*api.Pod) {}),
			EventsListHangs:  true,
			PodEndPhase:      api.PodUnknown,
			Error:            true,
			ExpectEventsList: true,
			// poll_timeout plus at most one poll_interval of overshoot.
			MaxWait: time.Duration(common.KubernetesPollTimeout+common.KubernetesPollInterval) * time.Second,
			VerifyError: func(t *testing.T, err error) {
				assert.ErrorContains(t, err, "timed out waiting for pod to start (last phase: Pending)")
			},
		},
	}

	for _, test := range tests {
		t.Run(test.Name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				retries = 0
				eventsLists := 0
				var lastListEnd time.Time
				clientFunc := func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/events") {
						eventsLists++
						if !lastListEnd.IsZero() {
							assert.GreaterOrEqual(t, time.Since(lastListEnd), sandboxCheckInterval,
								"events LIST paced from when the previous one returned")
						}
						defer func() { lastListEnd = time.Now() }()
						if test.EventsListHangs {
							start := time.Now()
							<-req.Context().Done()
							assert.LessOrEqual(t, time.Since(start), 30*time.Second, "events LIST cut off")
							return nil, req.Context().Err()
						}
						events := test.Events
						if events == nil {
							events = &api.EventList{}
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Body:       objBody(codec, events),
							Header:     map[string][]string{common.ContentType: {"application/json"}},
						}, nil
					}
					return test.ClientFunc(req)
				}
				c := testKubernetesClient(version, fake.CreateHTTPClient(clientFunc))

				var output strings.Builder
				fw := testWriter{
					call: func(b []byte) (int, error) {
						output.Write(b)
						if retries < test.Retries {
							if !strings.Contains(string(b), "Waiting for pod") {
								t.Errorf("[%s] Expected to continue waiting for pod. Got: '%s'", test.Name, string(b))
							}
						}
						return len(b), nil
					},
				}
				waitStart := time.Now()
				phase, err := waitForPodRunning(t.Context(), c, test.Pod, fw, test.Config, nil)
				if test.MaxWait > 0 {
					assert.LessOrEqual(t, time.Since(waitStart), test.MaxWait, "[%s] wait bounded by poll_timeout", test.Name)
				}

				if err != nil && !test.Error {
					t.Errorf("[%s] Expected success. Got: %s", test.Name, err.Error())
					return
				}

				if phase != test.PodEndPhase {
					t.Errorf("[%s] Invalid end state. Expected '%v', got: '%v'", test.Name, test.PodEndPhase, phase)
					return
				}

				if test.ExactRetries && retries < test.Retries {
					t.Errorf("[%s] Not enough retries. Expected: %d, got: %d", test.Name, test.Retries, retries)
					return
				}

				for _, s := range test.ExpectContains {
					if !strings.Contains(output.String(), s) {
						t.Errorf("[%s] Expected output to contain %q. Got: %s", test.Name, s, output.String())
					}
				}
				if test.ExpectOutput != "" {
					assert.Equal(t, test.ExpectOutput, output.String())
				}
				for _, s := range test.ExpectNotContains {
					if strings.Contains(output.String(), s) {
						t.Errorf("[%s] Expected output not to contain %q. Got: %s", test.Name, s, output.String())
					}
				}

				if test.ExpectNoEventsList {
					assert.Zero(t, eventsLists, "[%s] Expected no events LIST to be issued", test.Name)
				}
				if test.ExpectEventsList {
					assert.NotZero(t, eventsLists, "[%s] Expected an events LIST", test.Name)
				}

				if test.VerifyError != nil {
					test.VerifyError(t, err)
				}
			})
		})
	}
}

func TestWaitForPodLogsNodeName(t *testing.T) {
	pod := &api.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "test-ns"},
		Spec:       api.PodSpec{NodeName: "node-1"},
		Status: api.PodStatus{
			Phase:             api.PodRunning,
			ContainerStatuses: []api.ContainerStatus{{Name: buildContainerName, Ready: true}},
		},
	}
	e := newExecutor()
	e.pod = pod
	e.kubeClient = testclient.NewClientset(pod)
	e.Build = &common.Build{
		Runner:       &common.RunnerConfig{},
		ExecutorData: &executorData{PodName: pod.Name},
	}

	require.NoError(t, e.waitForPod(t.Context(), nopWriteCloser{}))
	fields := common.GetExecutorLogFields(e.Build.ExecutorData)
	assert.Equal(t, map[string]string{"pod_name": "test-pod", "node_name": "node-1"}, fields)
}

func TestGetPodLogUsesBuildContainer(t *testing.T) {
	version, _ := testVersionAndCodec()
	var container string
	httpClient := fake.CreateHTTPClient(func(req *http.Request) (*http.Response, error) {
		container = req.URL.Query().Get("container")
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	pod := &api.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "test-ns"}}

	require.NoError(t, getPodLog(t.Context(), testKubernetesClient(version, httpClient), pod))
	assert.Equal(t, buildContainerName, container)
}

func TestCreateResourceList(t *testing.T) {
	mustGetParseError := func(t *testing.T, s string) error {
		_, err := resource.ParseQuantity(s)
		require.Error(t, err)
		return err
	}

	tests := []struct {
		Name             string
		CPU              string
		Memory           string
		EphemeralStorage string
		Expected         api.ResourceList
		Error            error
	}{
		{
			Name:     "empty values",
			Expected: api.ResourceList{},
		},
		{
			Name:             "cpu and memory",
			CPU:              "500m",
			Memory:           "1024Mi",
			EphemeralStorage: "2048Mi",
			Expected: api.ResourceList{
				api.ResourceCPU:              resource.MustParse("500m"),
				api.ResourceMemory:           resource.MustParse("1024Mi"),
				api.ResourceEphemeralStorage: resource.MustParse("2048Mi"),
			},
		},
		{
			Name: "only cpu",
			CPU:  "500m",
			Expected: api.ResourceList{
				api.ResourceCPU: resource.MustParse("500m"),
			},
		},
		{
			Name:   "only memory",
			Memory: "1024Mi",
			Expected: api.ResourceList{
				api.ResourceMemory: resource.MustParse("1024Mi"),
			},
		},
		{
			Name:             "only ephemeral storage",
			EphemeralStorage: "3024Mi",
			Expected: api.ResourceList{
				api.ResourceEphemeralStorage: resource.MustParse("3024Mi"),
			},
		},
		{
			Name:     "invalid cpu",
			CPU:      "100j",
			Expected: api.ResourceList{},
			Error: &resourceQuantityError{
				resource: "cpu",
				value:    "100j",
				inner:    mustGetParseError(t, "100j"),
			},
		},
		{
			Name:     "invalid memory",
			Memory:   "200j",
			Expected: api.ResourceList{},
			Error: &resourceQuantityError{
				resource: "memory",
				value:    "200j",
				inner:    mustGetParseError(t, "200j"),
			},
		},
		{
			Name:             "invalid ephemeral storage",
			EphemeralStorage: "200j",
			Expected:         api.ResourceList{},
			Error: &resourceQuantityError{
				resource: "ephemeralStorage",
				value:    "200j",
				inner:    mustGetParseError(t, "200j"),
			},
		},
	}

	for _, test := range tests {
		t.Run(test.Name, func(t *testing.T) {
			actual, err := createResourceList(test.CPU, test.Memory, test.EphemeralStorage)
			assert.Equal(t, test.Error, err)
			assert.Equal(t, test.Expected, actual)
		})
	}
}

type testWriter struct {
	call func([]byte) (int, error)
}

func (t testWriter) Write(b []byte) (int, error) {
	return t.call(b)
}

func objBody(codec runtime.Codec, obj runtime.Object) io.ReadCloser {
	return io.NopCloser(bytes.NewReader([]byte(runtime.EncodeOrDie(codec, obj))))
}

func testKubernetesClient(version string, httpClient *http.Client) *kubernetes.Clientset {
	conf := restclient.Config{
		ContentConfig: restclient.ContentConfig{
			GroupVersion: &schema.GroupVersion{Version: version},
			ContentType:  runtime.ContentTypeJSON,
		},
	}
	kube := kubernetes.NewForConfigOrDie(&conf)
	fakeClient := fake.RESTClient{Client: httpClient}
	kube.RESTClient().(*restclient.RESTClient).Client = fakeClient.Client
	kube.CoreV1().RESTClient().(*restclient.RESTClient).Client = fakeClient.Client
	kube.ExtensionsV1beta1().RESTClient().(*restclient.RESTClient).Client = fakeClient.Client
	kube.PolicyV1().RESTClient().(*restclient.RESTClient).Client = fakeClient.Client

	return kube
}

// minimal port from k8s.io/kubernetes/pkg/testapi
func testVersionAndCodec() (version string, codec runtime.Codec) {
	scheme := runtime.NewScheme()

	_ = scheme.AddIgnoredConversionType(&metav1.TypeMeta{}, &metav1.TypeMeta{})
	scheme.AddKnownTypes(
		api.SchemeGroupVersion,
		&api.Pod{},
		&api.ServiceAccount{},
		&api.Secret{},
		&api.Event{},
		&api.EventList{},
		&metav1.Status{},
	)

	codecs := runtimeserializer.NewCodecFactory(scheme)
	codec = codecs.LegacyCodec(api.SchemeGroupVersion)
	version = api.SchemeGroupVersion.Version

	return
}

func TestSanitizeLabel(t *testing.T) {
	tests := []struct {
		Name string
		In   string
		Out  string
	}{
		{
			Name: "valid label",
			In:   "label",
			Out:  "label",
		},
		{
			Name: "invalid label",
			In:   "label++@",
			Out:  "label",
		},
		{
			Name: "invalid label start end character",
			In:   "--label-",
			Out:  "label",
		},
		{
			Name: "invalid label too long",
			In:   "labellabellabellabellabellabellabellabellabellabellabellabellabel",
			Out:  "labellabellabellabellabellabellabellabellabellabellabellabellab",
		},
		{
			Name: "invalid characters",
			In:   "a\xc5z",
			Out:  "a_z",
		},
	}
	for _, test := range tests {
		t.Run(test.Name, func(t *testing.T) {
			assert.Equal(t, sanitizeLabel(test.In), test.Out)
		})
	}
}

func TestBuildVariables(t *testing.T) {
	bv := []spec.Variable{
		{Key: "k", Value: "__nope__"},
		{Key: "filetype", Value: "secret-stuff", File: true},
		{Key: "k", Value: "v"},
		{Key: "RUNNER_TEMP_PROJECT_DIR", Value: "/foo/bar", Public: true, Internal: true},
	}

	validate := func(t *testing.T, envVars []api.EnvVar) {
		assert.Len(t, envVars, 3)
		assert.Equal(t, envVars[0], api.EnvVar{Name: "k", Value: "v"})
		assert.Equal(t, envVars[1], api.EnvVar{Name: "filetype", Value: "/foo/bar/filetype"})
		assert.Equal(t, envVars[2], api.EnvVar{Name: "RUNNER_TEMP_PROJECT_DIR", Value: "/foo/bar"})
	}

	envVars := buildVariables(bv)
	validate(t, envVars)
}

func TestBuildVariablesDollarEscaping(t *testing.T) {
	tests := map[string]struct {
		inputValue    string
		expectedValue string
	}{
		"bare dollar reference is escaped": {
			inputValue:    "$FOO",
			expectedValue: "$$FOO",
		},
		"parenthesised reference is escaped": {
			inputValue:    "$(FOO)",
			expectedValue: "$$(FOO)",
		},
		"double dollar is escaped to quadruple dollar": {
			inputValue:    "$$",
			expectedValue: "$$$$",
		},
		"password with multiple dollars is fully escaped": {
			inputValue:    "p@$$word",
			expectedValue: "p@$$$$word",
		},
		"value without dollar is unchanged": {
			inputValue:    "plain-value",
			expectedValue: "plain-value",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			bv := []spec.Variable{
				{Key: "VAR", Value: tc.inputValue},
			}
			envVars := buildVariables(bv)
			require.Len(t, envVars, 1)
			assert.Equal(t, tc.expectedValue, envVars[0].Value)
		})
	}
}

func TestGetContainerStatus(t *testing.T) {
	const containerName = "some-container"

	testCases := map[string]struct {
		statuses []api.ContainerStatus
		expectOK bool
	}{
		"no statuses": {},
		"container has status": {
			statuses: []api.ContainerStatus{
				{Name: containerName},
			},
			expectOK: true,
		},
		"container has no status": {
			statuses: []api.ContainerStatus{
				{Name: "some-other-container"},
			},
		},
	}

	for tn, tc := range testCases {
		t.Run(tn, func(t *testing.T) {
			status, ok := getContainerStatus(tc.statuses, containerName)

			if tc.expectOK {
				assert.True(t, ok)
				assert.NotEqual(t, api.ContainerStatus{}, status, "expected not to receive the zero-value")
			} else {
				assert.False(t, ok)
			}
		})
	}
}

func TestWaitForRunningContainer(t *testing.T) {
	const (
		podName       = "some-pod"
		podNamespace  = "some-namespace"
		containerName = "some-container"
	)
	podTemplate := func(podName, containerName string) *api.Pod {
		return &api.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      podName,
				Namespace: podNamespace,
			},
			Status: api.PodStatus{
				ContainerStatuses: []api.ContainerStatus{
					{Name: containerName},
				},
			},
		}
	}
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	ctx := t.Context()

	tests := map[string]struct {
		waiter     func(*testing.T, context.Context, kubernetes.Interface, chan struct{})
		podUpdater func(*testing.T, context.Context, k8stesting.ObjectTracker, chan struct{})
	}{
		"container not found": {
			waiter: func(
				t *testing.T,
				ctx context.Context,
				fakeKubeClient kubernetes.Interface,
				returnChan chan struct{},
			) {
				err := waitForRunningContainer(ctx, fakeKubeClient, 0, podNamespace, podName, containerName)
				assert.Error(t, err, "expected error from the container waiter")
				assert.ErrorContains(t, err, "container status for \"some-container\" not found")
				close(returnChan)
			},
			podUpdater: func(
				t *testing.T,
				ctx context.Context,
				tracker k8stesting.ObjectTracker,
				watcherChan chan struct{},
			) {
				<-watcherChan

				pod := podTemplate(podName, "another-container")
				err := tracker.Add(pod)
				require.NoError(t, err, "adding the pod to the tracker")

				pod.Status.ContainerStatuses[0].State.Waiting = &api.ContainerStateWaiting{}
				err = tracker.Update(gvr, pod, podNamespace)
				require.NoError(t, err, "updating container to waiting")

				pod.Status.ContainerStatuses[0].State.Running = &api.ContainerStateRunning{}
				err = tracker.Update(gvr, pod, podNamespace)
				require.NoError(t, err, "updating container to running")
			},
		},
		"no failure": {
			waiter: func(
				t *testing.T,
				ctx context.Context,
				fakeKubeClient kubernetes.Interface,
				returnChan chan struct{},
			) {
				err := waitForRunningContainer(ctx, fakeKubeClient, 0, podNamespace, podName, containerName)
				assert.NoError(t, err, "expected no error from the container waiter")
				close(returnChan)
			},
			podUpdater: func(
				t *testing.T,
				ctx context.Context,
				tracker k8stesting.ObjectTracker,
				watcherChan chan struct{},
			) {
				<-watcherChan

				pod := podTemplate(podName, containerName)
				err := tracker.Add(pod)
				require.NoError(t, err, "adding the pod to the tracker")

				pod.Status.ContainerStatuses[0].State.Waiting = &api.ContainerStateWaiting{}
				err = tracker.Update(gvr, pod, podNamespace)
				require.NoError(t, err, "updating container to waiting")

				pod.Status.ContainerStatuses[0].State.Running = &api.ContainerStateRunning{}
				err = tracker.Update(gvr, pod, podNamespace)
				require.NoError(t, err, "updating container to running")
			},
		},
		"container terminated with non-zero status": {
			waiter: func(
				t *testing.T,
				ctx context.Context,
				fakeKubeClient kubernetes.Interface,
				returnChan chan struct{},
			) {
				err := waitForRunningContainer(ctx, fakeKubeClient, 0, podNamespace, podName, containerName)
				assert.Error(t, err, "expected error from the container waiter")
				assert.ErrorContains(t, err, "container \"some-container\" terminated with non-zero status: 1")
				close(returnChan)
			},
			podUpdater: func(
				t *testing.T,
				ctx context.Context,
				tracker k8stesting.ObjectTracker,
				watcherChan chan struct{},
			) {
				<-watcherChan

				pod := podTemplate(podName, containerName)
				err := tracker.Add(pod)
				require.NoError(t, err, "adding the pod to the tracker")

				pod.Status.ContainerStatuses[0].State.Waiting = &api.ContainerStateWaiting{}
				err = tracker.Update(gvr, pod, podNamespace)
				require.NoError(t, err, "updating container to waiting")

				pod.Status.ContainerStatuses[0].State.Terminated = &api.ContainerStateTerminated{ExitCode: 1}
				err = tracker.Update(gvr, pod, podNamespace)
				require.NoError(t, err, "updating container to terminated")
			},
		},
		"container terminated with zero status": {
			waiter: func(
				t *testing.T,
				ctx context.Context,
				fakeKubeClient kubernetes.Interface,
				returnChan chan struct{},
			) {
				err := waitForRunningContainer(ctx, fakeKubeClient, 0, podNamespace, podName, containerName)
				assert.NoError(t, err, "no error from the container waiter")
				close(returnChan)
			},
			podUpdater: func(
				t *testing.T,
				ctx context.Context,
				tracker k8stesting.ObjectTracker,
				watcherChan chan struct{},
			) {
				<-watcherChan

				pod := podTemplate(podName, containerName)
				err := tracker.Add(pod)
				require.NoError(t, err, "adding the pod to the tracker")

				pod.Status.ContainerStatuses[0].State.Waiting = &api.ContainerStateWaiting{}
				err = tracker.Update(gvr, pod, podNamespace)
				require.NoError(t, err, "updating container to waiting")

				pod.Status.ContainerStatuses[0].State.Terminated = &api.ContainerStateTerminated{ExitCode: 0}
				err = tracker.Update(gvr, pod, podNamespace)
				require.NoError(t, err, "updating container to terminated")
			},
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			// Channels to synchronize the test steps
			watcherChan := make(chan struct{})
			returnChan := make(chan struct{})

			fakeKubeClient := testclient.NewClientset()
			tracker := fakeKubeClient.Tracker()

			fakeKubeClient.PrependWatchReactor("pods", func(action k8stesting.Action) (handled bool, ret watch.Interface, err error) {
				watchAction, ok := action.(k8stesting.WatchAction)
				require.True(t, ok, "action is not a WatchAction, action: %+v", action)

				assert.Equal(t, podNamespace, watchAction.GetNamespace())
				assert.Equal(t, gvr, watchAction.GetResource())
				assert.Equal(t, "metadata.name="+podName+",status.phase=Running", watchAction.GetWatchRestrictions().Fields.String())

				watch, err := tracker.Watch(watchAction.GetResource(), watchAction.GetNamespace())
				if err != nil {
					return false, nil, err
				}

				// Start the process by signaling to add the pod
				close(watcherChan)

				return true, watch, nil
			})

			go tt.waiter(t, ctx, fakeKubeClient, returnChan)
			go tt.podUpdater(t, ctx, tracker, watcherChan)

			select {
			case <-returnChan:
			case <-time.After(5 * time.Second):
				obj, err := tracker.Get(gvr, podNamespace, podName)
				assert.NoError(t, err, "getting current pod state")
				require.FailNowf(t, "container waiter did not return in time", "current object state: %+v", obj)
			}
		})
	}
}

func TestIsRunning(t *testing.T) {
	tests := map[string]struct {
		statuses   []api.ContainerStatus
		phase      api.PodPhase
		containers []string
		isRunning  bool
	}{
		"pod running no containers checked": {
			statuses: []api.ContainerStatus{
				{Name: buildContainerName, Ready: true},
			},
			phase:      api.PodRunning,
			containers: nil,
			isRunning:  true,
		},
		"pod running build container checked": {
			statuses: []api.ContainerStatus{
				{Name: buildContainerName, Ready: true},
			},
			phase:      api.PodRunning,
			containers: []string{buildContainerName},
			isRunning:  true,
		},
		"pod running build container not ready": {
			statuses: []api.ContainerStatus{
				{Name: buildContainerName, Ready: false},
			},
			phase:      api.PodRunning,
			containers: []string{buildContainerName},
			isRunning:  false,
		},
		"pod failed build container ready": {
			statuses: []api.ContainerStatus{
				{Name: buildContainerName, Ready: true},
			},
			phase:      api.PodFailed,
			containers: []string{buildContainerName},
			isRunning:  false,
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			pod := &api.Pod{
				Status: api.PodStatus{
					Phase:             tt.phase,
					ContainerStatuses: tt.statuses,
				},
			}

			result, _ := isRunning(pod, tt.containers...)
			assert.Equal(t, tt.isRunning, result)
		})
	}
}
