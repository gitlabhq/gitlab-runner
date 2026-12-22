//go:build !integration

package common

import (
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	api "k8s.io/api/core/v1"

	clihelpers "gitlab.com/gitlab-org/golang-cli-helpers"

	"gitlab.com/gitlab-org/gitlab-runner/cache/cacheconfig"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	"gitlab.com/gitlab-org/gitlab-runner/helpers"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/featureflags"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/process"
)

func TestConfigParse(t *testing.T) {
	httpHeaders := []KubernetesLifecycleHTTPGetHeader{
		{Name: "header_name_1", Value: "header_value_1"},
		{Name: "header_name_2", Value: "header_value_2"},
	}

	tests := map[string]struct {
		config         string
		validateConfig func(t *testing.T, config *Config)
		expectedErr    string
	}{
		"parse Service as table with only name": {
			config: `
				[[runners]]
				[[runners.docker.services]]
				name = "svc1"
				[[runners.docker.services]]
				name = "svc2"
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Equal(t, 1, len(config.Runners))
				require.Equal(t, 2, len(config.Runners[0].Docker.Services))
				assert.Equal(t, "svc1", config.Runners[0].Docker.Services[0].Name)
				assert.Equal(t, "", config.Runners[0].Docker.Services[0].Alias)
				assert.Equal(t, "svc2", config.Runners[0].Docker.Services[1].Name)
				assert.Equal(t, "", config.Runners[0].Docker.Services[1].Alias)
			},
		},
		"parse Service as table with only alias": {
			config: `
				[[runners]]
				[[runners.docker.services]]
				alias = "svc1"
				[[runners.docker.services]]
				alias = "svc2"
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Equal(t, 1, len(config.Runners))
				require.Equal(t, 2, len(config.Runners[0].Docker.Services))
				assert.Equal(t, "", config.Runners[0].Docker.Services[0].Name)
				assert.Equal(t, "svc1", config.Runners[0].Docker.Services[0].Alias)
				assert.Equal(t, "", config.Runners[0].Docker.Services[1].Name)
				assert.Equal(t, "svc2", config.Runners[0].Docker.Services[1].Alias)
			},
		},
		"parse Service as table": {
			config: `
				[[runners]]
				[[runners.docker.services]]
				name = "svc1"
				alias = "svc1_alias"
				[[runners.docker.services]]
				name = "svc2"
				alias = "svc2_alias"
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Equal(t, 1, len(config.Runners))
				require.Equal(t, 2, len(config.Runners[0].Docker.Services))
				assert.Equal(t, "svc1", config.Runners[0].Docker.Services[0].Name)
				assert.Equal(t, "svc1_alias", config.Runners[0].Docker.Services[0].Alias)
				assert.Equal(t, "svc2", config.Runners[0].Docker.Services[1].Name)
				assert.Equal(t, "svc2_alias", config.Runners[0].Docker.Services[1].Alias)
			},
		},
		"parse Service as table int value name": {
			config: `
				[[runners]]
				[[runners.docker.services]]
				name = 5
			`,
			expectedErr: "incompatible types: TOML value has type int64; destination has type string",
		},
		"parse Service as table int value alias": {
			config: `
				[[runners]]
				[[runners.docker.services]]
				name = "svc1"
				alias = 5
			`,
			expectedErr: "incompatible types: TOML value has type int64; destination has type string",
		},
		"parse Service runners.docker and runners.docker.services": {
			config: `
				[[runners]]
				[runners.docker]
				image = "image"
				[[runners.docker.services]]
				name = "svc1"
				[[runners.docker.services]]
				name = "svc2"
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Equal(t, 1, len(config.Runners))
				require.Equal(t, 2, len(config.Runners[0].Docker.Services))
				assert.Equal(t, "image", config.Runners[0].Docker.Image)
			},
		},
		"parse Service runners.docker.services environment": {
			config: `
				[[runners]]
				[runners.docker]
				[[runners.docker.services]]
				name = "svc1"
				environment = ["ENV1=value1", "ENV2=value2"]
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Equal(t, 1, len(config.Runners))
				require.Equal(t, 1, len(config.Runners[0].Docker.Services))
				require.Equal(t, 2, len(config.Runners[0].Docker.Services[0].Environment))
				assert.Equal(t, "ENV1=value1", config.Runners[0].Docker.Services[0].Environment[0])
				assert.Equal(t, "ENV2=value2", config.Runners[0].Docker.Services[0].Environment[1])
			},
		},
		"parse pause pod image pull secrets": {
			config: `
						[[runners]]
							executor = "kubernetes"
								[runners.kubernetes]
									[runners.kubernetes.autoscaler]
										pause_pod_image = "internal-registry.example.com/pause:latest"
											pause_pod_image_pull_secrets = ["internal-registry-secret"]
					`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Equal(t, 1, len(config.Runners))

				autoscaler := config.Runners[0].Kubernetes.Autoscaler

				assert.Equal(t, "internal-registry.example.com/pause:latest", autoscaler.PausePodImage)
				assert.Equal(t, []string{"internal-registry-secret"}, autoscaler.PausePodImagePullSecrets)
			},
		},
		"parse pause pod labels and annotations": {
			config: `
						[[runners]]
							executor = "kubernetes"
								[runners.kubernetes]
									[runners.kubernetes.autoscaler]
										[runners.kubernetes.autoscaler.pause_pod_labels]
											"team" = "platform-ci"
											"tags.datadoghq.com/env" = "prd"
										[runners.kubernetes.autoscaler.pause_pod_annotations]
											"arm/include" = "true"
					`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Equal(t, 1, len(config.Runners))

				autoscaler := config.Runners[0].Kubernetes.Autoscaler

				assert.Equal(t, map[string]string{
					"team":                   "platform-ci",
					"tags.datadoghq.com/env": "prd",
				}, autoscaler.PausePodLabels)
				assert.Equal(t, map[string]string{"arm/include": "true"}, autoscaler.PausePodAnnotations)
			},
		},
		"parse Docker Container Labels with string key and value": {
			config: `
                        [[runners]]
                                [runners.docker]
                                        image = "image"
                                        [runners.docker.container_labels]
                                                "my.docker.TestContainerlabel1" = "TestContainerlabel-1"
                `,
			validateConfig: func(t *testing.T, config *Config) {
				require.Equal(t, 1, len(config.Runners))

				runner := config.Runners[0]
				require.NotNil(t, runner.RunnerSettings.Docker.ContainerLabels)
				require.NotNil(t, runner.RunnerSettings.Docker.ContainerLabels["my.docker.TestContainerlabel1"])
				require.Equal(
					t,
					"TestContainerlabel-1",
					runner.RunnerSettings.Docker.ContainerLabels["my.docker.TestContainerlabel1"],
				)
			},
		},
		"parse Docker Container Labels with integer key and value": {
			config: `
                        [[runners]]
                                [runners.docker]
                                        image = "image"
                                        [runners.docker.container_labels]
                                                5 = 5
                `,
			expectedErr: "incompatible types: TOML value has type int64; destination has type string",
		},
		"parse Docker Container Labels with integer value": {
			config: `
                        [[runners]]
                                [runners.docker]
                                        image = "image"
                                        [runners.docker.container_labels]
                                                "my.docker.TestContainerlabel1" = 5
                `,
			expectedErr: "incompatible types: TOML value has type int64; destination has type string",
		},
		"parse Docker Container Labels with integer key": {
			config: `
                        [[runners]]
                                [runners.docker]
                                        image = "image"
                                        [runners.docker.container_labels]
                                                5 = "TestContainerlabel-1"
                `,
		},
		"check node affinities": {
			config: `
				[[runners]]
					[runners.kubernetes]
						[runners.kubernetes.affinity]
							[runners.kubernetes.affinity.node_affinity]
								[[runners.kubernetes.affinity.node_affinity.preferred_during_scheduling_ignored_during_execution]]
									weight = 100
									[runners.kubernetes.affinity.node_affinity.preferred_during_scheduling_ignored_during_execution.preference]
										[[runners.kubernetes.affinity.node_affinity.preferred_during_scheduling_ignored_during_execution.preference.match_expressions]]
											key = "cpu_speed"
											operator = "In"
											values = ["fast"]
								[[runners.kubernetes.affinity.node_affinity.preferred_during_scheduling_ignored_during_execution]]
									weight = 50
									[runners.kubernetes.affinity.node_affinity.preferred_during_scheduling_ignored_during_execution.preference]
										[[runners.kubernetes.affinity.node_affinity.preferred_during_scheduling_ignored_during_execution.preference.match_expressions]]
											key = "core_count"
											operator = "In"
											values = ["high", "32"]
										[[runners.kubernetes.affinity.node_affinity.preferred_during_scheduling_ignored_during_execution.preference.match_expressions]]
											key = "cpu_type"
											operator = "In"
											values = ["x86, arm", "i386"]
								[[runners.kubernetes.affinity.node_affinity.preferred_during_scheduling_ignored_during_execution]]
									weight = 20
									[runners.kubernetes.affinity.node_affinity.preferred_during_scheduling_ignored_during_execution.preference]
										[[runners.kubernetes.affinity.node_affinity.preferred_during_scheduling_ignored_during_execution.preference.match_fields]]
											key = "zone"
											operator = "In"
											values = ["us-east"]
								[runners.kubernetes.affinity.node_affinity.required_during_scheduling_ignored_during_execution]
									[[runners.kubernetes.affinity.node_affinity.required_during_scheduling_ignored_during_execution.node_selector_terms]]
										[[runners.kubernetes.affinity.node_affinity.required_during_scheduling_ignored_during_execution.node_selector_terms.match_expressions]]
											key = "kubernetes.io/e2e-az-name"
											operator = "In"
											values = [
												"e2e-az1",
												"e2e-az2"
											]
										[[runners.kubernetes.affinity.node_affinity.required_during_scheduling_ignored_during_execution.node_selector_terms]]
											[[runners.kubernetes.affinity.node_affinity.required_during_scheduling_ignored_during_execution.node_selector_terms.match_fields]]
												 key = "kubernetes.io/e2e-az-name/field"
												 operator = "In"
												 values = [
												   "e2e-az1"
												 ]

			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Len(t, config.Runners, 1)
				require.NotNil(t, config.Runners[0].Kubernetes.Affinity)
				require.NotNil(t, config.Runners[0].Kubernetes.Affinity.NodeAffinity)

				nodeAffinity := config.Runners[0].Kubernetes.Affinity.NodeAffinity

				require.Len(t, nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution, 3)
				assert.Equal(t, int32(100), nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].Weight)
				require.NotNil(t, nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].Preference)
				require.Len(t, nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].Preference.MatchExpressions, 1)
				assert.Equal(t, "In", nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].Preference.MatchExpressions[0].Operator)
				assert.Equal(t, "cpu_speed", nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].Preference.MatchExpressions[0].Key)
				assert.Equal(t, "fast", nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].Preference.MatchExpressions[0].Values[0])

				assert.Equal(t, int32(50), nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[1].Weight)
				require.NotNil(t, nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[1].Preference)
				require.Len(t, nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[1].Preference.MatchExpressions, 2)
				assert.Equal(t, "In", nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[1].Preference.MatchExpressions[0].Operator)
				assert.Equal(t, "core_count", nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[1].Preference.MatchExpressions[0].Key)
				assert.Equal(t, []string{"high", "32"}, nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[1].Preference.MatchExpressions[0].Values)
				assert.Equal(t, "In", nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[1].Preference.MatchExpressions[1].Operator)
				assert.Equal(t, "cpu_type", nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[1].Preference.MatchExpressions[1].Key)
				assert.Equal(t, []string{"x86, arm", "i386"}, nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[1].Preference.MatchExpressions[1].Values)

				assert.Equal(t, int32(20), nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[2].Weight)
				require.NotNil(t, nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[2].Preference)
				require.Len(t, nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[2].Preference.MatchFields, 1)
				assert.Equal(t, "zone", nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[2].Preference.MatchFields[0].Key)
				assert.Equal(t, "In", nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[2].Preference.MatchFields[0].Operator)
				assert.Equal(t, []string{"us-east"}, nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[2].Preference.MatchFields[0].Values)

				require.NotNil(t, nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution)
				require.Len(t, nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms, 2)
				require.Len(t, nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions, 1)
				require.Len(t, nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchFields, 0)
				assert.Equal(t, "kubernetes.io/e2e-az-name", nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions[0].Key)
				assert.Equal(t, "In", nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions[0].Operator)
				assert.Equal(t, []string{"e2e-az1", "e2e-az2"}, nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions[0].Values)

				assert.Equal(t, "kubernetes.io/e2e-az-name/field", nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[1].MatchFields[0].Key)
				assert.Equal(t, "In", nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[1].MatchFields[0].Operator)
				assert.Equal(t, []string{"e2e-az1"}, nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[1].MatchFields[0].Values)
			},
		},
		"check pod affinities": {
			config: `
				[[runners]]
					[runners.kubernetes]
						[runners.kubernetes.affinity]
							[runners.kubernetes.affinity.pod_affinity]
								[[runners.kubernetes.affinity.pod_affinity.required_during_scheduling_ignored_during_execution]]
									topology_key = "failure-domain.beta.kubernetes.io/zone"
									namespaces = ["namespace_1", "namespace_2"]
									[runners.kubernetes.affinity.pod_affinity.required_during_scheduling_ignored_during_execution.label_selector]
										[[runners.kubernetes.affinity.pod_affinity.required_during_scheduling_ignored_during_execution.label_selector.match_expressions]]
											key = "security"
											operator = "In"
											values = ["S1"]
									[runners.kubernetes.affinity.pod_affinity.required_during_scheduling_ignored_during_execution.namespace_selector]
										[[runners.kubernetes.affinity.pod_affinity.required_during_scheduling_ignored_during_execution.namespace_selector.match_expressions]]
											key = "security"
											operator = "In"
											values = ["S1"]

								[[runners.kubernetes.affinity.pod_affinity.preferred_during_scheduling_ignored_during_execution]]
								weight = 100
								[runners.kubernetes.affinity.pod_affinity.preferred_during_scheduling_ignored_during_execution.pod_affinity_term]
									topology_key = "failure-domain.beta.kubernetes.io/zone"
									[runners.kubernetes.affinity.pod_affinity.preferred_during_scheduling_ignored_during_execution.pod_affinity_term.label_selector]
										[[runners.kubernetes.affinity.pod_affinity.preferred_during_scheduling_ignored_during_execution.pod_affinity_term.label_selector.match_expressions]]
											key = "security_2"
											operator = "In"
											values = ["S2"]
									[runners.kubernetes.affinity.pod_affinity.preferred_during_scheduling_ignored_during_execution.pod_affinity_term.namespace_selector]
										[[runners.kubernetes.affinity.pod_affinity.preferred_during_scheduling_ignored_during_execution.pod_affinity_term.namespace_selector.match_expressions]]
											key = "security_2"
											operator = "In"
											values = ["S2"]
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Len(t, config.Runners, 1)
				require.NotNil(t, config.Runners[0].Kubernetes.Affinity)
				require.NotNil(t, config.Runners[0].Kubernetes.Affinity.PodAffinity)

				podAffinity := config.Runners[0].Kubernetes.Affinity.PodAffinity
				require.Len(t, podAffinity.RequiredDuringSchedulingIgnoredDuringExecution, 1)
				required := podAffinity.RequiredDuringSchedulingIgnoredDuringExecution

				assert.Equal(t, "failure-domain.beta.kubernetes.io/zone", required[0].TopologyKey)
				assert.Equal(t, []string{"namespace_1", "namespace_2"}, required[0].Namespaces)

				require.NotNil(t, required[0].LabelSelector)
				require.Len(t, required[0].LabelSelector.MatchExpressions, 1)
				requiredMatchExp := required[0].LabelSelector.MatchExpressions[0]
				assert.Equal(t, "security", requiredMatchExp.Key)
				assert.Equal(t, "In", requiredMatchExp.Operator)
				assert.Equal(t, []string{"S1"}, requiredMatchExp.Values)

				require.NotNil(t, required[0].NamespaceSelector)
				require.Len(t, required[0].NamespaceSelector.MatchExpressions, 1)
				requiredMatchExp = required[0].NamespaceSelector.MatchExpressions[0]
				assert.Equal(t, "security", requiredMatchExp.Key)
				assert.Equal(t, "In", requiredMatchExp.Operator)
				assert.Equal(t, []string{"S1"}, requiredMatchExp.Values)

				require.Len(t, podAffinity.PreferredDuringSchedulingIgnoredDuringExecution, 1)
				preferred := podAffinity.PreferredDuringSchedulingIgnoredDuringExecution
				assert.Equal(t, int32(100), preferred[0].Weight)
				assert.Empty(t, preferred[0].PodAffinityTerm.Namespaces)
				assert.Equal(t, "failure-domain.beta.kubernetes.io/zone", preferred[0].PodAffinityTerm.TopologyKey)

				require.NotNil(t, preferred[0].PodAffinityTerm.LabelSelector)
				require.Len(t, preferred[0].PodAffinityTerm.LabelSelector.MatchExpressions, 1)
				preferredMatchExp := preferred[0].PodAffinityTerm.LabelSelector.MatchExpressions[0]
				assert.Equal(t, "security_2", preferredMatchExp.Key)
				assert.Equal(t, "In", preferredMatchExp.Operator)
				assert.Equal(t, []string{"S2"}, preferredMatchExp.Values)

				require.NotNil(t, preferred[0].PodAffinityTerm.NamespaceSelector)
				require.Len(t, preferred[0].PodAffinityTerm.NamespaceSelector.MatchExpressions, 1)
				preferredMatchExp = preferred[0].PodAffinityTerm.NamespaceSelector.MatchExpressions[0]
				assert.Equal(t, "security_2", preferredMatchExp.Key)
				assert.Equal(t, "In", preferredMatchExp.Operator)
				assert.Equal(t, []string{"S2"}, preferredMatchExp.Values)
			},
		},
		"check pod affinity match_label_keys and mismatch_label_keys": {
			config: `
				[[runners]]
					[runners.kubernetes]
						[runners.kubernetes.affinity]
							[runners.kubernetes.affinity.pod_affinity]
								[[runners.kubernetes.affinity.pod_affinity.required_during_scheduling_ignored_during_execution]]
									topology_key = "topology.kubernetes.io/zone"
									match_label_keys = ["pod-template-hash"]
									mismatch_label_keys = ["tenant"]
									[runners.kubernetes.affinity.pod_affinity.required_during_scheduling_ignored_during_execution.label_selector]
										[runners.kubernetes.affinity.pod_affinity.required_during_scheduling_ignored_during_execution.label_selector.match_labels]
											app = "database"
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Len(t, config.Runners, 1)
				require.NotNil(t, config.Runners[0].Kubernetes.Affinity.PodAffinity)

				required := config.Runners[0].Kubernetes.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution
				require.Len(t, required, 1)
				assert.Equal(t, []string{"pod-template-hash"}, required[0].MatchLabelKeys)
				assert.Equal(t, []string{"pod-template-hash"}, required[0].GetPodAffinityTerm().MatchLabelKeys)
				assert.Equal(t, []string{"tenant"}, required[0].MismatchLabelKeys)
				assert.Equal(t, []string{"tenant"}, required[0].GetPodAffinityTerm().MismatchLabelKeys)
			},
		},
		"check pod anti affinities": {
			config: `
				[[runners]]
					[runners.kubernetes]
						[runners.kubernetes.affinity]
							[runners.kubernetes.affinity.pod_anti_affinity]
								[[runners.kubernetes.affinity.pod_anti_affinity.required_during_scheduling_ignored_during_execution]]
									topology_key = "failure-domain.beta.kubernetes.io/zone"
									namespaces = ["namespace_1", "namespace_2"]
									[runners.kubernetes.affinity.pod_anti_affinity.required_during_scheduling_ignored_during_execution.label_selector]
										[[runners.kubernetes.affinity.pod_anti_affinity.required_during_scheduling_ignored_during_execution.label_selector.match_expressions]]
											key = "security"
											operator = "In"
											values = ["S1"]
									[runners.kubernetes.affinity.pod_anti_affinity.required_during_scheduling_ignored_during_execution.namespace_selector]
										[[runners.kubernetes.affinity.pod_anti_affinity.required_during_scheduling_ignored_during_execution.namespace_selector.match_expressions]]
											key = "security"
											operator = "In"
											values = ["S1"]

								[[runners.kubernetes.affinity.pod_anti_affinity.preferred_during_scheduling_ignored_during_execution]]
								weight = 100
								[runners.kubernetes.affinity.pod_anti_affinity.preferred_during_scheduling_ignored_during_execution.pod_affinity_term]
									topology_key = "failure-domain.beta.kubernetes.io/zone"
									[runners.kubernetes.affinity.pod_anti_affinity.preferred_during_scheduling_ignored_during_execution.pod_affinity_term.label_selector]
										[[runners.kubernetes.affinity.pod_anti_affinity.preferred_during_scheduling_ignored_during_execution.pod_affinity_term.label_selector.match_expressions]]
											key = "security_2"
											operator = "In"
											values = ["S2"]
									[runners.kubernetes.affinity.pod_anti_affinity.preferred_during_scheduling_ignored_during_execution.pod_affinity_term.namespace_selector]
										[[runners.kubernetes.affinity.pod_anti_affinity.preferred_during_scheduling_ignored_during_execution.pod_affinity_term.namespace_selector.match_expressions]]
											key = "security_2"
											operator = "In"
											values = ["S2"]
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Len(t, config.Runners, 1)
				require.NotNil(t, config.Runners[0].Kubernetes.Affinity)
				require.NotNil(t, config.Runners[0].Kubernetes.Affinity.PodAntiAffinity)

				podAntiAffinity := config.Runners[0].Kubernetes.Affinity.PodAntiAffinity
				require.Len(t, podAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution, 1)
				required := podAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0]

				assert.Equal(t, "failure-domain.beta.kubernetes.io/zone", required.TopologyKey)
				assert.Equal(t, []string{"namespace_1", "namespace_2"}, required.Namespaces)

				require.NotNil(t, required.LabelSelector)
				require.Len(t, required.LabelSelector.MatchExpressions, 1)
				requiredMatchExp := required.LabelSelector.MatchExpressions[0]
				assert.Equal(t, "security", requiredMatchExp.Key)
				assert.Equal(t, "In", requiredMatchExp.Operator)
				assert.Equal(t, []string{"S1"}, requiredMatchExp.Values)

				require.NotNil(t, required.NamespaceSelector)
				require.Len(t, required.NamespaceSelector.MatchExpressions, 1)
				requiredMatchExp = required.NamespaceSelector.MatchExpressions[0]
				assert.Equal(t, "security", requiredMatchExp.Key)
				assert.Equal(t, "In", requiredMatchExp.Operator)
				assert.Equal(t, []string{"S1"}, requiredMatchExp.Values)

				require.Len(t, podAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution, 1)
				preferred := podAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0]
				assert.Equal(t, int32(100), preferred.Weight)
				assert.Empty(t, preferred.PodAffinityTerm.Namespaces)
				assert.Equal(t, "failure-domain.beta.kubernetes.io/zone", preferred.PodAffinityTerm.TopologyKey)

				require.NotNil(t, preferred.PodAffinityTerm.LabelSelector)
				require.Len(t, preferred.PodAffinityTerm.LabelSelector.MatchExpressions, 1)
				preferredMatchExp := preferred.PodAffinityTerm.LabelSelector.MatchExpressions[0]
				assert.Equal(t, "security_2", preferredMatchExp.Key)
				assert.Equal(t, "In", preferredMatchExp.Operator)
				assert.Equal(t, []string{"S2"}, preferredMatchExp.Values)

				require.NotNil(t, preferred.PodAffinityTerm.NamespaceSelector)
				require.Len(t, preferred.PodAffinityTerm.NamespaceSelector.MatchExpressions, 1)
				preferredMatchExp = preferred.PodAffinityTerm.NamespaceSelector.MatchExpressions[0]
				assert.Equal(t, "security_2", preferredMatchExp.Key)
				assert.Equal(t, "In", preferredMatchExp.Operator)
				assert.Equal(t, []string{"S2"}, preferredMatchExp.Values)
			},
		},
		"check that GracefulKillTimeout and ForceKillTimeout can't be set": {
			config: `
				[[runners]]
					GracefulKillTimeout = 30
					ForceKillTimeout = 10
			`,
			validateConfig: func(t *testing.T, config *Config) {
				assert.Nil(t, config.Runners[0].GracefulKillTimeout)
				assert.Nil(t, config.Runners[0].ForceKillTimeout)
			},
		},
		"setting DNS policy to none": {
			config: `
				[[runners]]
					[runners.kubernetes]
						dns_policy = 'none'
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Len(t, config.Runners, 1)

				dnsPolicy, err := config.Runners[0].Kubernetes.DNSPolicy.Get()
				assert.NoError(t, err)
				assert.Equal(t, api.DNSNone, dnsPolicy)
			},
		},
		"setting DNS policy to default": {
			config: `
				[[runners]]
					[runners.kubernetes]
						dns_policy = 'default'
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Len(t, config.Runners, 1)

				dnsPolicy, err := config.Runners[0].Kubernetes.DNSPolicy.Get()
				assert.NoError(t, err)
				assert.Equal(t, api.DNSDefault, dnsPolicy)
			},
		},
		"setting DNS policy to cluster-first": {
			config: `
				[[runners]]
					[runners.kubernetes]
						dns_policy = 'cluster-first'
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Len(t, config.Runners, 1)

				dnsPolicy, err := config.Runners[0].Kubernetes.DNSPolicy.Get()
				assert.NoError(t, err)
				assert.Equal(t, api.DNSClusterFirst, dnsPolicy)
			},
		},
		"setting DNS policy to cluster-first-with-host-net": {
			config: `
				[[runners]]
					[runners.kubernetes]
						dns_policy = 'cluster-first-with-host-net'
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Len(t, config.Runners, 1)

				dnsPolicy, err := config.Runners[0].Kubernetes.DNSPolicy.Get()
				assert.NoError(t, err)
				assert.Equal(t, api.DNSClusterFirstWithHostNet, dnsPolicy)
			},
		},
		"fail setting DNS policy to invalid value": {
			config: `
				[[runners]]
					[runners.kubernetes]
						dns_policy = 'some-invalid-policy'
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Len(t, config.Runners, 1)

				dnsPolicy, err := config.Runners[0].Kubernetes.DNSPolicy.Get()
				assert.Error(t, err)
				assert.Empty(t, dnsPolicy)
			},
		},
		"fail setting DNS policy to empty value returns default value": {
			config: `
				[[runners]]
					[runners.kubernetes]
						dns_policy = ''
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Len(t, config.Runners, 1)

				dnsPolicy, err := config.Runners[0].Kubernetes.DNSPolicy.Get()
				assert.NoError(t, err)
				assert.Equal(t, api.DNSClusterFirst, dnsPolicy)
			},
		},
		"check empty container lifecycle": {
			config: `
				[[runners]]
					[runners.kubernetes]
						namespace = "default"
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Len(t, config.Runners, 1)

				lifecycleCfg := config.Runners[0].Kubernetes.GetContainerLifecycle()
				assert.Nil(t, lifecycleCfg.PostStart)
				assert.Nil(t, lifecycleCfg.PreStop)
			},
		},
		"check postStart execAction configuration": {
			config: `
				[[runners]]
					[runners.kubernetes]
						namespace = "default"
						[runners.kubernetes.container_lifecycle.post_start.exec]
							command = ["ls", "-l"]
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Len(t, config.Runners, 1)

				lifecycleCfg := config.Runners[0].Kubernetes.GetContainerLifecycle()
				assert.NotNil(t, lifecycleCfg.PostStart)

				assert.Equal(t, []string{"ls", "-l"}, lifecycleCfg.PostStart.Exec.Command)
				assert.Nil(t, nil, lifecycleCfg.PostStart.HTTPGet)
				assert.Nil(t, nil, lifecycleCfg.PostStart.TCPSocket)
			},
		},
		"check postStart httpGetAction configuration": {
			config: `
				[[runners]]
					[runners.kubernetes]
						namespace = "default"
						[runners.kubernetes.container_lifecycle.post_start.http_get]
							port = 8080
							host = "localhost"
							path = "/test"
							[[runners.kubernetes.container_lifecycle.post_start.http_get.http_headers]]
								name = "header_name_1"
								value = "header_value_1"
							[[runners.kubernetes.container_lifecycle.post_start.http_get.http_headers]]
								name = "header_name_2"
								value = "header_value_2"
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Len(t, config.Runners, 1)

				lifecycleCfg := config.Runners[0].Kubernetes.GetContainerLifecycle()
				assert.NotNil(t, lifecycleCfg.PostStart)

				assert.Equal(t, 8080, lifecycleCfg.PostStart.HTTPGet.Port)
				assert.Equal(t, "localhost", lifecycleCfg.PostStart.HTTPGet.Host)
				assert.Equal(t, "/test", lifecycleCfg.PostStart.HTTPGet.Path)
				assert.Equal(t, httpHeaders, lifecycleCfg.PostStart.HTTPGet.HTTPHeaders)
			},
		},
		"check postStart tcpSocketAction configuration": {
			config: `
				[[runners]]
					[runners.kubernetes]
						namespace = "default"
						[runners.kubernetes.container_lifecycle.post_start.tcp_socket]
							port = 8080
							host = "localhost"
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Len(t, config.Runners, 1)

				lifecycleCfg := config.Runners[0].Kubernetes.GetContainerLifecycle()
				assert.NotNil(t, lifecycleCfg.PostStart)

				assert.Equal(t, 8080, lifecycleCfg.PostStart.TCPSocket.Port)
				assert.Equal(t, "localhost", lifecycleCfg.PostStart.TCPSocket.Host)
			},
		},
		"check preStop execAction configuration": {
			config: `
				[[runners]]
					[runners.kubernetes]
						namespace = "default"
						[runners.kubernetes.container_lifecycle.pre_stop.exec]
							command = ["ls", "-l"]
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Len(t, config.Runners, 1)

				lifecycleCfg := config.Runners[0].Kubernetes.GetContainerLifecycle()
				assert.NotNil(t, lifecycleCfg.PreStop)

				assert.Equal(t, []string{"ls", "-l"}, lifecycleCfg.PreStop.Exec.Command)
				assert.Nil(t, nil, lifecycleCfg.PreStop.HTTPGet)
				assert.Nil(t, nil, lifecycleCfg.PreStop.TCPSocket)
			},
		},
		"check preStop httpGetAction configuration": {
			config: `
				[[runners]]
					[runners.kubernetes]
						namespace = "default"
						[runners.kubernetes.container_lifecycle.pre_stop.http_get]
						port = 8080
						host = "localhost"
						path = "/test"
						[[runners.kubernetes.container_lifecycle.pre_stop.http_get.http_headers]]
							name = "header_name_1"
							value = "header_value_1"
						[[runners.kubernetes.container_lifecycle.pre_stop.http_get.http_headers]]
							name = "header_name_2"
							value = "header_value_2"
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Len(t, config.Runners, 1)

				lifecycleCfg := config.Runners[0].Kubernetes.GetContainerLifecycle()
				assert.NotNil(t, lifecycleCfg.PreStop)

				assert.Equal(t, 8080, lifecycleCfg.PreStop.HTTPGet.Port)
				assert.Equal(t, "localhost", lifecycleCfg.PreStop.HTTPGet.Host)
				assert.Equal(t, "/test", lifecycleCfg.PreStop.HTTPGet.Path)
				assert.Equal(t, httpHeaders, lifecycleCfg.PreStop.HTTPGet.HTTPHeaders)
			},
		},
		"check preStop tcpSocketAction configuration": {
			config: `
				[[runners]]
					[runners.kubernetes]
						namespace = "default"
						[runners.kubernetes.container_lifecycle.pre_stop.tcp_socket]
							port = 8080
							host = "localhost"
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Len(t, config.Runners, 1)

				lifecycleCfg := config.Runners[0].Kubernetes.GetContainerLifecycle()
				assert.NotNil(t, lifecycleCfg.PreStop)

				assert.Equal(t, 8080, lifecycleCfg.PreStop.TCPSocket.Port)
				assert.Equal(t, "localhost", lifecycleCfg.PreStop.TCPSocket.Host)
			},
		},
		"setting Priority Class to priority-1": {
			config: `
				[[runners]]
					[runners.kubernetes]
						priority_class_name = 'priority-1'
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Len(t, config.Runners, 1)

				priorityClassName := config.Runners[0].Kubernetes.PriorityClassName
				assert.Equal(t, "priority-1", priorityClassName)
			},
		},
		"setting scheduler_name to foobar": {
			config: `
				[[runners]]
					[runners.kubernetes]
						scheduler_name = 'foobar'
			`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Len(t, config.Runners, 1)

				schedulerName := config.Runners[0].Kubernetes.SchedulerName
				assert.Equal(t, "foobar", schedulerName)
			},
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			cfg := NewConfig()
			_, err := toml.Decode(tt.config, cfg)
			if tt.expectedErr != "" {
				assert.ErrorContains(t, err, tt.expectedErr)
				return
			}

			assert.NoError(t, err)
			if tt.validateConfig != nil {
				tt.validateConfig(t, cfg)
			}
		})
	}
}

func TestKubernetesHostAliases(t *testing.T) {
	tests := map[string]struct {
		config              KubernetesConfig
		expectedHostAliases []api.HostAlias
	}{
		"parse Kubernetes HostAliases with empty list": {
			config:              KubernetesConfig{},
			expectedHostAliases: nil,
		},
		"parse Kubernetes HostAliases with unique ips": {
			config: KubernetesConfig{
				HostAliases: []KubernetesHostAliases{
					{
						IP:        "127.0.0.1",
						Hostnames: []string{"web1", "web2"},
					},
					{
						IP:        "192.168.1.1",
						Hostnames: []string{"web14", "web15"},
					},
				},
			},
			expectedHostAliases: []api.HostAlias{
				{
					IP:        "127.0.0.1",
					Hostnames: []string{"web1", "web2"},
				},
				{
					IP:        "192.168.1.1",
					Hostnames: []string{"web14", "web15"},
				},
			},
		},
		"parse Kubernetes HostAliases with duplicated ip": {
			config: KubernetesConfig{
				HostAliases: []KubernetesHostAliases{
					{
						IP:        "127.0.0.1",
						Hostnames: []string{"web1", "web2"},
					},
					{
						IP:        "127.0.0.1",
						Hostnames: []string{"web14", "web15"},
					},
				},
			},
			expectedHostAliases: []api.HostAlias{
				{
					IP:        "127.0.0.1",
					Hostnames: []string{"web1", "web2"},
				},
				{
					IP:        "127.0.0.1",
					Hostnames: []string{"web14", "web15"},
				},
			},
		},
		"parse Kubernetes HostAliases with duplicated hostname": {
			config: KubernetesConfig{
				HostAliases: []KubernetesHostAliases{
					{
						IP:        "127.0.0.1",
						Hostnames: []string{"web1", "web1", "web2"},
					},
					{
						IP:        "127.0.0.1",
						Hostnames: []string{"web1", "web15"},
					},
				},
			},
			expectedHostAliases: []api.HostAlias{
				{
					IP:        "127.0.0.1",
					Hostnames: []string{"web1", "web1", "web2"},
				},
				{
					IP:        "127.0.0.1",
					Hostnames: []string{"web1", "web15"},
				},
			},
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			assert.Equal(t, tt.expectedHostAliases, tt.config.GetHostAliases())
		})
	}
}

func TestService_ToImageDefinition(t *testing.T) {
	tests := map[string]struct {
		service       Service
		expectedImage spec.Image
	}{
		"empty service": {
			service:       Service{},
			expectedImage: spec.Image{},
		},
		"only name": {
			service:       Service{Name: "name"},
			expectedImage: spec.Image{Name: "name"},
		},
		"only alias": {
			service:       Service{Alias: "alias"},
			expectedImage: spec.Image{Alias: "alias"},
		},
		"name and alias": {
			service:       Service{Name: "name", Alias: "alias"},
			expectedImage: spec.Image{Name: "name", Alias: "alias"},
		},
		"only aliases": {
			service:       Service{Alias: "alias-1 alias-2"},
			expectedImage: spec.Image{Alias: "alias-1 alias-2"},
		},
		"name and aliases": {
			service:       Service{Name: "name", Alias: "alias-1 alias-2"},
			expectedImage: spec.Image{Name: "name", Alias: "alias-1 alias-2"},
		},
		"command specified": {
			service:       Service{Name: "name", Command: []string{"executable", "param1", "param2"}},
			expectedImage: spec.Image{Name: "name", Command: []string{"executable", "param1", "param2"}},
		},
		"entrypoint specified": {
			service:       Service{Name: "name", Entrypoint: []string{"executable", "param3", "param4"}},
			expectedImage: spec.Image{Name: "name", Entrypoint: []string{"executable", "param3", "param4"}},
		},
		"command and entrypoint specified": {
			service: Service{
				Name:       "name",
				Command:    []string{"executable", "param1", "param2"},
				Entrypoint: []string{"executable", "param3", "param4"},
			},
			expectedImage: spec.Image{
				Name:       "name",
				Command:    []string{"executable", "param1", "param2"},
				Entrypoint: []string{"executable", "param3", "param4"},
			},
		},
		"environment specified": {
			service: Service{Name: "name", Environment: []string{"ENV1=value1", "ENV2=value2"}},
			expectedImage: spec.Image{Name: "name", Variables: spec.Variables{
				{Key: "ENV1", Value: "value1", Internal: true},
				{Key: "ENV2", Value: "value2", Internal: true},
			}},
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			assert.Equal(t, tt.expectedImage, tt.service.ToImageDefinition())
		})
	}
}

func TestDockerMachine(t *testing.T) {
	timeNow := func() time.Time {
		return time.Date(2020, 05, 05, 20, 00, 00, 0, time.Local)
	}
	activeTimePeriod := []string{fmt.Sprintf("* * %d * * * *", timeNow().Hour())}
	inactiveTimePeriod := []string{fmt.Sprintf("* * %d * * * *", timeNow().Add(2*time.Hour).Hour())}
	invalidTimePeriod := []string{"invalid period"}

	oldPeriodTimer := periodTimer
	defer func() {
		periodTimer = oldPeriodTimer
	}()
	periodTimer = timeNow

	tests := map[string]struct {
		config            *DockerMachine
		expectedIdleCount int
		expectedIdleTime  int
		expectedErr       error
	}{
		"global config only": {
			config:            &DockerMachine{IdleCount: 1, IdleTime: 1000},
			expectedIdleCount: 1,
			expectedIdleTime:  1000,
		},
		"offpeak active ignored": {
			config: &DockerMachine{
				IdleCount:        1,
				IdleTime:         1000,
				OffPeakPeriods:   activeTimePeriod,
				OffPeakIdleCount: 2,
				OffPeakIdleTime:  2000,
			},
			expectedIdleCount: 1,
			expectedIdleTime:  1000,
		},
		"offpeak inactive ignored": {
			config: &DockerMachine{
				IdleCount:        1,
				IdleTime:         1000,
				OffPeakPeriods:   inactiveTimePeriod,
				OffPeakIdleCount: 2,
				OffPeakIdleTime:  2000,
			},
			expectedIdleCount: 1,
			expectedIdleTime:  1000,
		},
		"offpeak invalid format ignored": {
			config: &DockerMachine{
				OffPeakPeriods:   invalidTimePeriod,
				OffPeakIdleCount: 2,
				OffPeakIdleTime:  2000,
			},
			expectedIdleCount: 0,
			expectedIdleTime:  0,
		},
		"autoscaling config active": {
			config: &DockerMachine{
				IdleCount: 1,
				IdleTime:  1000,
				AutoscalingConfigs: []*DockerMachineAutoscaling{
					{
						Periods:   activeTimePeriod,
						IdleCount: 2,
						IdleTime:  2000,
					},
				},
			},
			expectedIdleCount: 2,
			expectedIdleTime:  2000,
		},
		"autoscaling config inactive": {
			config: &DockerMachine{
				IdleCount: 1,
				IdleTime:  1000,
				AutoscalingConfigs: []*DockerMachineAutoscaling{
					{
						Periods:   inactiveTimePeriod,
						IdleCount: 2,
						IdleTime:  2000,
					},
				},
			},
			expectedIdleCount: 1,
			expectedIdleTime:  1000,
		},
		"last matching autoscaling config is selected": {
			config: &DockerMachine{
				IdleCount: 1,
				IdleTime:  1000,
				AutoscalingConfigs: []*DockerMachineAutoscaling{
					{
						Periods:   activeTimePeriod,
						IdleCount: 2,
						IdleTime:  2000,
					},
					{
						Periods:   activeTimePeriod,
						IdleCount: 3,
						IdleTime:  3000,
					},
				},
			},
			expectedIdleCount: 3,
			expectedIdleTime:  3000,
		},
		"autoscaling overrides offpeak config": {
			config: &DockerMachine{
				IdleCount:        1,
				IdleTime:         1000,
				OffPeakPeriods:   activeTimePeriod,
				OffPeakIdleCount: 2,
				OffPeakIdleTime:  2000,
				AutoscalingConfigs: []*DockerMachineAutoscaling{
					{
						Periods:   activeTimePeriod,
						IdleCount: 3,
						IdleTime:  3000,
					},
					{
						Periods:   activeTimePeriod,
						IdleCount: 4,
						IdleTime:  4000,
					},
					{
						Periods:   inactiveTimePeriod,
						IdleCount: 5,
						IdleTime:  5000,
					},
				},
			},
			expectedIdleCount: 4,
			expectedIdleTime:  4000,
		},
		"autoscaling invalid period config": {
			config: &DockerMachine{
				IdleCount: 1,
				IdleTime:  1000,
				AutoscalingConfigs: []*DockerMachineAutoscaling{
					{
						Periods:   []string{"invalid period"},
						IdleCount: 3,
						IdleTime:  3000,
					},
				},
			},
			expectedIdleCount: 0,
			expectedIdleTime:  0,
			expectedErr:       new(InvalidTimePeriodsError),
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			err := tt.config.CompilePeriods()
			if tt.expectedErr != nil {
				assert.ErrorIs(t, err, tt.expectedErr)
				return
			}
			assert.NoError(t, err, "should not return err on good period compile")
			assert.Equal(t, tt.expectedIdleCount, tt.config.GetIdleCount())
			assert.Equal(t, tt.expectedIdleTime, tt.config.GetIdleTime())
		})
	}
}

func TestDockerMachine_Warmup(t *testing.T) {
	t.Run("disabled by default", func(t *testing.T) {
		config := &DockerMachine{IdleCount: 200}
		assert.False(t, config.WarmupEnabled())
		assert.Equal(t, 0, config.GetWarmupIdleTarget())
		assert.Equal(t, 0, config.GetWarmupReadyMachines())
	})

	t.Run("defaults", func(t *testing.T) {
		config := &DockerMachine{IdleCount: 200, WarmupIdleFraction: 0.75}
		assert.True(t, config.WarmupEnabled())
		assert.Equal(t, 150, config.GetWarmupIdleTarget())
		assert.Equal(t, 120, config.GetWarmupReadyMachines())
		assert.Equal(t, 10*time.Minute, config.GetWarmupDuration())
	})

	t.Run("explicit values", func(t *testing.T) {
		config := &DockerMachine{IdleCount: 10, WarmupIdleFraction: 0.5, WarmupReadyFraction: 0.5, WarmupDuration: time.Minute}
		assert.Equal(t, 5, config.GetWarmupIdleTarget())
		assert.Equal(t, 3, config.GetWarmupReadyMachines())
		assert.Equal(t, time.Minute, config.GetWarmupDuration())
	})

	t.Run("target never exceeds IdleCount", func(t *testing.T) {
		config := &DockerMachine{IdleCount: 10, WarmupIdleFraction: 2}
		assert.Equal(t, 10, config.GetWarmupIdleTarget())
	})

	t.Run("target rounds to nearest", func(t *testing.T) {
		assert.Equal(t, 63, (&DockerMachine{IdleCount: 90, WarmupIdleFraction: 0.7}).GetWarmupIdleTarget())
		assert.Equal(t, 29, (&DockerMachine{IdleCount: 100, WarmupIdleFraction: 0.29}).GetWarmupIdleTarget())
		assert.Equal(t, 3, (&DockerMachine{IdleCount: 5, WarmupIdleFraction: 0.5}).GetWarmupIdleTarget())
	})

	t.Run("follows the active autoscaling period", func(t *testing.T) {
		config := &DockerMachine{
			IdleCount:          200,
			WarmupIdleFraction: 0.5,
			AutoscalingConfigs: []*DockerMachineAutoscaling{{
				Periods:   []string{"* * * * * * *"},
				IdleCount: 40,
			}},
		}
		require.NoError(t, config.CompilePeriods())
		assert.Equal(t, 20, config.GetWarmupIdleTarget())
	})
}

func TestRunnerSettings_GetGracefulKillTimeout_GetForceKillTimeout(t *testing.T) {
	tests := map[string]struct {
		config                      RunnerSettings
		expectedGracefulKillTimeout time.Duration
		expectedForceKillTimeout    time.Duration
	}{
		"undefined": {
			config:                      RunnerSettings{},
			expectedGracefulKillTimeout: process.GracefulTimeout,
			expectedForceKillTimeout:    process.KillTimeout,
		},
		"timeouts lower than 0": {
			config: RunnerSettings{
				GracefulKillTimeout: func(i int) *int { return &i }(-10),
				ForceKillTimeout:    func(i int) *int { return &i }(-10),
			},
			expectedGracefulKillTimeout: process.GracefulTimeout,
			expectedForceKillTimeout:    process.KillTimeout,
		},
		"timeouts greater than 0": {
			config: RunnerSettings{
				GracefulKillTimeout: func(i int) *int { return &i }(30),
				ForceKillTimeout:    func(i int) *int { return &i }(15),
			},
			expectedGracefulKillTimeout: 30 * time.Second,
			expectedForceKillTimeout:    15 * time.Second,
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			assert.Equal(t, tt.expectedGracefulKillTimeout, tt.config.GetGracefulKillTimeout())
			assert.Equal(t, tt.expectedForceKillTimeout, tt.config.GetForceKillTimeout())
		})
	}
}

func TestDockerConfig_GetPullPolicies(t *testing.T) {
	tests := map[string]struct {
		config               DockerConfig
		expectedPullPolicies []DockerPullPolicy
		expectedErr          bool
	}{
		"nil pull_policy": {
			config:               DockerConfig{},
			expectedPullPolicies: []DockerPullPolicy{PullPolicyAlways},
			expectedErr:          false,
		},
		"empty pull_policy": {
			config:               DockerConfig{PullPolicy: StringOrArray{}},
			expectedPullPolicies: []DockerPullPolicy{PullPolicyAlways},
			expectedErr:          false,
		},
		"empty string pull_policy": {
			config:      DockerConfig{PullPolicy: StringOrArray{""}},
			expectedErr: true,
		},
		"known elements in pull_policy": {
			config: DockerConfig{
				PullPolicy: StringOrArray{PullPolicyAlways, PullPolicyIfNotPresent, PullPolicyNever},
			},
			expectedPullPolicies: []DockerPullPolicy{PullPolicyAlways, PullPolicyIfNotPresent, PullPolicyNever},
			expectedErr:          false,
		},
		"invalid pull_policy": {
			config:      DockerConfig{PullPolicy: StringOrArray{"invalid"}},
			expectedErr: true,
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			policies, err := tt.config.GetPullPolicies()

			if tt.expectedErr {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tt.expectedPullPolicies, policies)
		})
	}
}

func TestDockerConfig_GetAllowedPullPolicies(t *testing.T) {
	tests := map[string]struct {
		config               DockerConfig
		expectedPullPolicies []DockerPullPolicy
		expectedErr          bool
	}{
		"nil allowed_pull_policies": {
			config:               DockerConfig{},
			expectedPullPolicies: []DockerPullPolicy{PullPolicyAlways},
			expectedErr:          false,
		},
		"empty allowed_pull_policies": {
			config:               DockerConfig{AllowedPullPolicies: []DockerPullPolicy{}},
			expectedPullPolicies: []DockerPullPolicy{PullPolicyAlways},
			expectedErr:          false,
		},
		"empty string allowed_pull_policies": {
			config:      DockerConfig{AllowedPullPolicies: []DockerPullPolicy{""}},
			expectedErr: true,
		},
		"known elements in allowed_pull_policies": {
			config: DockerConfig{
				AllowedPullPolicies: []DockerPullPolicy{PullPolicyAlways, PullPolicyNever},
			},
			expectedPullPolicies: []DockerPullPolicy{PullPolicyAlways, PullPolicyNever},
			expectedErr:          false,
		},
		"invalid allowed_pull_policies": {
			config:      DockerConfig{AllowedPullPolicies: []DockerPullPolicy{"invalid"}},
			expectedErr: true,
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			policies, err := tt.config.GetAllowedPullPolicies()

			if tt.expectedErr {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tt.expectedPullPolicies, policies)
		})
	}
}

func TestKubernetesConfig_GetAllowedPullPolicies(t *testing.T) {
	tests := map[string]struct {
		config               KubernetesConfig
		expectedPullPolicies []api.PullPolicy
		expectedErr          bool
	}{
		"nil allowed_pull_policies": {
			config:               KubernetesConfig{},
			expectedPullPolicies: []api.PullPolicy{""},
			expectedErr:          false,
		},
		"empty allowed_pull_policies": {
			config: KubernetesConfig{
				AllowedPullPolicies: []DockerPullPolicy{},
			},
			expectedPullPolicies: []api.PullPolicy{""},
			expectedErr:          false,
		},
		"empty string allowed_pull_policies": {
			config: KubernetesConfig{
				AllowedPullPolicies: []DockerPullPolicy{""},
			},
			expectedPullPolicies: []api.PullPolicy{""},
			expectedErr:          false,
		},
		"known elements in allowed_pull_policies": {
			config: KubernetesConfig{
				AllowedPullPolicies: []DockerPullPolicy{PullPolicyAlways, PullPolicyNever},
			},
			expectedPullPolicies: []api.PullPolicy{api.PullAlways, api.PullNever},
			expectedErr:          false,
		},
		"invalid allowed_pull_policies": {
			config: KubernetesConfig{
				AllowedPullPolicies: []DockerPullPolicy{"invalid"},
			},
			expectedErr: true,
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			policies, err := tt.config.GetAllowedPullPolicies()

			if tt.expectedErr {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tt.expectedPullPolicies, policies)
		})
	}
}

func TestKubernetesConfig_GetPullPolicies(t *testing.T) {
	tests := map[string]struct {
		config               KubernetesConfig
		expectedPullPolicies []api.PullPolicy
		expectedErr          bool
	}{
		"nil pull_policy": {
			config:               KubernetesConfig{},
			expectedPullPolicies: []api.PullPolicy{""},
			expectedErr:          false,
		},
		"empty pull_policy": {
			config:               KubernetesConfig{PullPolicy: StringOrArray{}},
			expectedPullPolicies: []api.PullPolicy{""},
			expectedErr:          false,
		},
		"empty string pull_policy": {
			config:               KubernetesConfig{PullPolicy: StringOrArray{""}},
			expectedPullPolicies: []api.PullPolicy{""},
			expectedErr:          false,
		},
		"known elements in pull_policy": {
			config: KubernetesConfig{
				PullPolicy: StringOrArray{PullPolicyAlways, PullPolicyIfNotPresent, PullPolicyNever},
			},
			expectedPullPolicies: []api.PullPolicy{api.PullAlways, api.PullIfNotPresent, api.PullNever},
			expectedErr:          false,
		},
		"invalid pull_policy": {
			config:      KubernetesConfig{PullPolicy: StringOrArray{"invalid"}},
			expectedErr: true,
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			policies, err := tt.config.GetPullPolicies()

			if tt.expectedErr {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tt.expectedPullPolicies, policies)
		})
	}
}

func TestKubernetesConfig_ConvertFromDockerPullPolicy(t *testing.T) {
	tests := map[string]struct {
		config               KubernetesConfig
		dockerPullPolicies   []DockerPullPolicy
		expectedPullPolicies []api.PullPolicy
		expectedErr          bool
	}{
		"valid list": {
			config:               KubernetesConfig{},
			dockerPullPolicies:   []DockerPullPolicy{PullPolicyAlways, PullPolicyIfNotPresent, PullPolicyNever},
			expectedPullPolicies: []api.PullPolicy{api.PullAlways, api.PullIfNotPresent, api.PullNever},
			expectedErr:          false,
		},
		"has an invalid pull policy": {
			config:               KubernetesConfig{},
			dockerPullPolicies:   []DockerPullPolicy{PullPolicyAlways, "invalid"},
			expectedPullPolicies: []api.PullPolicy{""},
			expectedErr:          true,
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			policies, err := tt.config.ConvertFromDockerPullPolicy(tt.dockerPullPolicies)

			if tt.expectedErr {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tt.expectedPullPolicies, policies)
		})
	}
}

func TestStringOrArray_UnmarshalTOML(t *testing.T) {
	tests := map[string]struct {
		toml           string
		expectedResult StringOrArray
		expectedErr    bool
	}{
		"no fields": {
			toml:           "",
			expectedResult: nil,
			expectedErr:    false,
		},
		"empty string_or_array": {
			toml:           `string_or_array = ""`,
			expectedResult: StringOrArray{""},
			expectedErr:    false,
		},
		"string": {
			toml:           `string_or_array = "always"`,
			expectedResult: StringOrArray{"always"},
			expectedErr:    false,
		},
		"slice with invalid single value": {
			toml:        `string_or_array = 10`,
			expectedErr: true,
		},
		"valid slice with multiple values": {
			toml:           `string_or_array = ["unknown", "always"]`,
			expectedResult: StringOrArray{"unknown", "always"},
			expectedErr:    false,
		},
		"slice with mixed values": {
			toml:        `string_or_array = ["unknown", 10]`,
			expectedErr: true,
		},
		"slice with invalid values": {
			toml:        `string_or_array = [true, false]`,
			expectedErr: true,
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			type Config struct {
				StringOrArray StringOrArray `toml:"string_or_array"`
			}

			var result Config
			_, err := toml.Decode(tt.toml, &result)

			if tt.expectedErr {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tt.expectedResult, result.StringOrArray)
		})
	}
}

func TestStringOrArray_UnmarshalFlag(t *testing.T) {
	tests := map[string]struct {
		value          string
		expectedResult StringOrArray
	}{
		"empty string": {
			value:          "",
			expectedResult: StringOrArray{},
		},
		"single value": {
			value:          "if-not-present",
			expectedResult: StringOrArray{"if-not-present"},
		},
		"comma separated values": {
			value:          "if-not-present,always",
			expectedResult: StringOrArray{"if-not-present", "always"},
		},
		"value with leading and trailing spaces": {
			value:          "  if-not-present , always ",
			expectedResult: StringOrArray{"if-not-present", "always"},
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			var s StringOrArray
			err := s.UnmarshalFlag(tt.value)
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedResult, s)
		})
	}
}

func TestStringOrArray_UnmarshalFlag_Repeated(t *testing.T) {
	tests := map[string]struct {
		values         []string
		expectedResult StringOrArray
	}{
		"repeated values accumulate": {
			values:         []string{"always", "if-not-present"},
			expectedResult: StringOrArray{"always", "if-not-present"},
		},
		"repeated comma separated values accumulate": {
			values:         []string{"always,if-not-present", "never"},
			expectedResult: StringOrArray{"always", "if-not-present", "never"},
		},
		"empty string clears accumulated values": {
			values:         []string{"always", ""},
			expectedResult: StringOrArray{},
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			var s StringOrArray
			for _, value := range tt.values {
				require.NoError(t, s.UnmarshalFlag(value))
			}
			assert.Equal(t, tt.expectedResult, s)
		})
	}
}

func TestKubernetesNFS_UnmarshalTOML(t *testing.T) {
	tests := map[string]struct {
		toml           string
		expectedResult KubernetesNFS
		expectedErr    string
	}{
		"all required fields present": {
			toml: `
				name       = "nfs-vol"
				mount_path = "/mnt/data"
				server     = "nfs.example.com"
				path       = "/exports/data"
			`,
			expectedResult: KubernetesNFS{
				Name:      "nfs-vol",
				MountPath: "/mnt/data",
				Server:    "nfs.example.com",
				Path:      "/exports/data",
			},
		},
		"optional fields set": {
			toml: `
				name       = "nfs-vol"
				mount_path = "/mnt/data"
				server     = "nfs.example.com"
				path       = "/exports/data"
				sub_path   = "subdir"
				read_only  = true
			`,
			expectedResult: KubernetesNFS{
				Name:      "nfs-vol",
				MountPath: "/mnt/data",
				Server:    "nfs.example.com",
				Path:      "/exports/data",
				SubPath:   "subdir",
				ReadOnly:  true,
			},
		},
		"missing name": {
			toml: `
				mount_path = "/mnt/data"
				server     = "nfs.example.com"
				path       = "/exports/data"
			`,
			expectedErr: "name",
		},
		"missing mount_path": {
			toml: `
				name   = "nfs-vol"
				server = "nfs.example.com"
				path   = "/exports/data"
			`,
			expectedErr: "mount_path",
		},
		"missing server": {
			toml: `
				name       = "nfs-vol"
				mount_path = "/mnt/data"
				path       = "/exports/data"
			`,
			expectedErr: "server",
		},
		"missing path": {
			toml: `
				name       = "nfs-vol"
				mount_path = "/mnt/data"
				server     = "nfs.example.com"
			`,
			expectedErr: "path",
		},
		"all required fields missing": {
			toml:        `read_only = true`,
			expectedErr: "name, mount_path, server, path",
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			type Config struct {
				NFS KubernetesNFS `toml:"nfs"`
			}

			var result Config
			_, err := toml.Decode("[nfs]\n"+tt.toml, &result)

			if tt.expectedErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedErr)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expectedResult, result.NFS)
		})
	}
}

func TestAutoscalerPolicyConfig_PreemptiveModeEnabled(t *testing.T) {
	tests := map[string]struct {
		internalValue *bool
		idleCount     int
		expectedValue bool
	}{
		"should return enabled when flag is true": {
			internalValue: new(true),
			expectedValue: true,
		},
		"should return turned off when flag is false": {
			internalValue: new(false),
			expectedValue: false,
		},
		"should return turned off when flag is false and idle count is greater than zero": {
			idleCount:     10,
			internalValue: new(false),
			expectedValue: false,
		},
		"should return turned off when value is not set and the idle count is zero": {
			idleCount:     0,
			internalValue: nil,
			expectedValue: false,
		},
		"should return enabled when value is not set and the idle count is greater than zero": {
			idleCount:     10,
			internalValue: nil,
			expectedValue: true,
		},
	}
	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			config := AutoscalerPolicyConfig{
				PreemptiveMode: tt.internalValue,
				IdleCount:      tt.idleCount,
			}

			result := config.PreemptiveModeEnabled()

			assert.Equal(t, tt.expectedValue, result)
		})
	}
}

func TestRunnerSettings_IsFeatureFlagOn(t *testing.T) {
	tests := map[string]struct {
		featureFlags  map[string]bool
		name          string
		expectedValue bool
	}{
		"feature flag not configured": {
			featureFlags:  map[string]bool{},
			name:          t.Name(),
			expectedValue: false,
		},
		"feature flag not configured but feature flag default is true": {
			featureFlags:  map[string]bool{},
			name:          featureflags.UseDirectDownload,
			expectedValue: true,
		},
		"feature flag on": {
			featureFlags: map[string]bool{
				t.Name(): true,
			},
			name:          t.Name(),
			expectedValue: true,
		},
		"feature flag off": {
			featureFlags: map[string]bool{
				featureflags.UseDirectDownload: false,
			},
			name:          t.Name(),
			expectedValue: false,
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			cfg := RunnerConfig{
				RunnerSettings: RunnerSettings{
					FeatureFlags: tt.featureFlags,
				},
			}

			on := cfg.IsFeatureFlagOn(tt.name)
			assert.Equal(t, tt.expectedValue, on)
		})
	}
}

func TestEffectivePrivilege(t *testing.T) {
	tests := map[string]struct {
		pod       bool
		container bool
		expected  bool
	}{
		"pod and container privileged": {
			pod:       true,
			container: true,
			expected:  true,
		},
		"pod privileged": {
			pod:       true,
			container: false,
			expected:  false,
		},
		"container privileged": {
			pod:       false,
			container: true,
			expected:  true,
		},
		"all unprivileged": {
			pod:       false,
			container: false,
			expected:  false,
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			effectivePrivileged := getContainerSecurityContextEffectiveFlagValue(&tt.container, &tt.pod)
			require.NotNil(t, effectivePrivileged)
			assert.Equal(t, tt.expected, *effectivePrivileged)
		})
	}
}

func TestContainerSecurityContext(t *testing.T) {
	tests := map[string]struct {
		getSecurityContext                  func(c *KubernetesConfig) *api.SecurityContext
		getExpectedContainerSecurityContext func() *api.SecurityContext
	}{
		"no container security context": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				return &api.SecurityContext{}
			},
		},
		"run as user - container security context": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					RunAsUser: new(int64(1000)),
				})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				runAsUser := int64(1000)
				return &api.SecurityContext{
					RunAsUser: &runAsUser,
				}
			},
		},
		"privileged - container security context": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					Privileged: new(true),
				})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				return &api.SecurityContext{
					Privileged: new(true),
				}
			},
		},
		"container privileged override - container security context": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				c.Privileged = new(true)
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					Privileged: new(false),
					RunAsUser:  new(int64(65535)),
				})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				runAsUser := int64(65535)
				return &api.SecurityContext{
					Privileged: new(false),
					RunAsUser:  &runAsUser,
				}
			},
		},
		"allow privilege escalation - not set on container security context": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					AllowPrivilegeEscalation: new(true),
				})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				return &api.SecurityContext{
					AllowPrivilegeEscalation: new(true),
				}
			},
		},
		"allow privilege escalation - set on container security context": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				c.AllowPrivilegeEscalation = new(true)
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					AllowPrivilegeEscalation: new(false),
				})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				return &api.SecurityContext{
					AllowPrivilegeEscalation: new(false),
				}
			},
		},
		"SELinux type label - container security context": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					SELinuxType: "spc_t",
				})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				return &api.SecurityContext{
					SELinuxOptions: &api.SELinuxOptions{Type: "spc_t"},
				}
			},
		},
		"proc mount - blank": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					ProcMount: "",
				})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				return &api.SecurityContext{
					ProcMount: nil,
				}
			},
		},
		"proc mount - invalid": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					ProcMount: "invalid",
				})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				return &api.SecurityContext{
					ProcMount: nil,
				}
			},
		},
		"proc mount - default": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					ProcMount: "default",
				})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				pm := api.DefaultProcMount

				return &api.SecurityContext{
					ProcMount: &pm,
				}
			},
		},
		"proc mount - unmasked": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					ProcMount: "unmasked",
				})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				pm := api.UnmaskedProcMount

				return &api.SecurityContext{
					ProcMount: &pm,
				}
			},
		},
		"seccomp profile - Unconfined": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					SeccompProfile: &KubernetesSeccompProfile{Type: "Unconfined"},
				})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				return &api.SecurityContext{
					SeccompProfile: &api.SeccompProfile{Type: api.SeccompProfileTypeUnconfined},
				}
			},
		},
		"seccomp profile - RuntimeDefault": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					SeccompProfile: &KubernetesSeccompProfile{Type: "RuntimeDefault"},
				})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				return &api.SecurityContext{
					SeccompProfile: &api.SeccompProfile{Type: api.SeccompProfileTypeRuntimeDefault},
				}
			},
		},
		"seccomp profile - Localhost with profile": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					SeccompProfile: &KubernetesSeccompProfile{Type: "Localhost", LocalhostProfile: "profiles/my-profile.json"},
				})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				localhostProfile := "profiles/my-profile.json"
				return &api.SecurityContext{
					SeccompProfile: &api.SeccompProfile{
						Type:             api.SeccompProfileTypeLocalhost,
						LocalhostProfile: &localhostProfile,
					},
				}
			},
		},
		"seccomp profile - Localhost without profile": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					SeccompProfile: &KubernetesSeccompProfile{Type: "Localhost"},
				})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				return &api.SecurityContext{
					SeccompProfile: nil,
				}
			},
		},
		"seccomp profile - invalid type": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					SeccompProfile: &KubernetesSeccompProfile{Type: "InvalidValue"},
				})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				return &api.SecurityContext{
					SeccompProfile: nil,
				}
			},
		},
		"apparmor profile - Unconfined": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					AppArmorProfile: &KubernetesAppArmorProfile{Type: "Unconfined"},
				})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				return &api.SecurityContext{
					AppArmorProfile: &api.AppArmorProfile{Type: api.AppArmorProfileTypeUnconfined},
				}
			},
		},
		"apparmor profile - RuntimeDefault": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					AppArmorProfile: &KubernetesAppArmorProfile{Type: "RuntimeDefault"},
				})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				return &api.SecurityContext{
					AppArmorProfile: &api.AppArmorProfile{Type: api.AppArmorProfileTypeRuntimeDefault},
				}
			},
		},
		"apparmor profile - Localhost with profile": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					AppArmorProfile: &KubernetesAppArmorProfile{Type: "Localhost", LocalhostProfile: "my-apparmor-profile"},
				})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				localhostProfile := "my-apparmor-profile"
				return &api.SecurityContext{
					AppArmorProfile: &api.AppArmorProfile{
						Type:             api.AppArmorProfileTypeLocalhost,
						LocalhostProfile: &localhostProfile,
					},
				}
			},
		},
		"apparmor profile - Localhost without profile": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					AppArmorProfile: &KubernetesAppArmorProfile{Type: "Localhost"},
				})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				return &api.SecurityContext{
					AppArmorProfile: nil,
				}
			},
		},
		"apparmor profile - invalid type": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					AppArmorProfile: &KubernetesAppArmorProfile{Type: "BadValue"},
				})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				return &api.SecurityContext{
					AppArmorProfile: nil,
				}
			},
		},
		"seccomp and apparmor combined": {
			getSecurityContext: func(c *KubernetesConfig) *api.SecurityContext {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					SeccompProfile:  &KubernetesSeccompProfile{Type: "Unconfined"},
					AppArmorProfile: &KubernetesAppArmorProfile{Type: "Unconfined"},
				})
			},
			getExpectedContainerSecurityContext: func() *api.SecurityContext {
				return &api.SecurityContext{
					SeccompProfile:  &api.SeccompProfile{Type: api.SeccompProfileTypeUnconfined},
					AppArmorProfile: &api.AppArmorProfile{Type: api.AppArmorProfileTypeUnconfined},
				}
			},
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			config := new(KubernetesConfig)
			scExpected := tt.getExpectedContainerSecurityContext()
			scActual := tt.getSecurityContext(config)
			assert.Equal(t, scExpected, scActual)
		})
	}
}

func TestPodSecurityContextSeccompAppArmor(t *testing.T) {
	tests := map[string]struct {
		podSecurityContext         KubernetesPodSecurityContext
		expectedPodSecurityContext *api.PodSecurityContext
	}{
		"no seccomp or apparmor set": {
			podSecurityContext:         KubernetesPodSecurityContext{},
			expectedPodSecurityContext: nil,
		},
		"seccomp profile - Unconfined at pod level": {
			podSecurityContext: KubernetesPodSecurityContext{
				SeccompProfile: &KubernetesSeccompProfile{Type: "Unconfined"},
			},
			expectedPodSecurityContext: &api.PodSecurityContext{
				SeccompProfile: &api.SeccompProfile{Type: api.SeccompProfileTypeUnconfined},
			},
		},
		"seccomp profile - RuntimeDefault at pod level": {
			podSecurityContext: KubernetesPodSecurityContext{
				SeccompProfile: &KubernetesSeccompProfile{Type: "RuntimeDefault"},
			},
			expectedPodSecurityContext: &api.PodSecurityContext{
				SeccompProfile: &api.SeccompProfile{Type: api.SeccompProfileTypeRuntimeDefault},
			},
		},
		"seccomp profile - Localhost at pod level": {
			podSecurityContext: KubernetesPodSecurityContext{
				SeccompProfile: &KubernetesSeccompProfile{Type: "Localhost", LocalhostProfile: "profiles/pod-profile.json"},
			},
			expectedPodSecurityContext: func() *api.PodSecurityContext {
				localhostProfile := "profiles/pod-profile.json"
				return &api.PodSecurityContext{
					SeccompProfile: &api.SeccompProfile{
						Type:             api.SeccompProfileTypeLocalhost,
						LocalhostProfile: &localhostProfile,
					},
				}
			}(),
		},
		"apparmor profile - Unconfined at pod level": {
			podSecurityContext: KubernetesPodSecurityContext{
				AppArmorProfile: &KubernetesAppArmorProfile{Type: "Unconfined"},
			},
			expectedPodSecurityContext: &api.PodSecurityContext{
				AppArmorProfile: &api.AppArmorProfile{Type: api.AppArmorProfileTypeUnconfined},
			},
		},
		"seccomp and apparmor combined at pod level": {
			podSecurityContext: KubernetesPodSecurityContext{
				SeccompProfile:  &KubernetesSeccompProfile{Type: "RuntimeDefault"},
				AppArmorProfile: &KubernetesAppArmorProfile{Type: "Unconfined"},
			},
			expectedPodSecurityContext: &api.PodSecurityContext{
				SeccompProfile:  &api.SeccompProfile{Type: api.SeccompProfileTypeRuntimeDefault},
				AppArmorProfile: &api.AppArmorProfile{Type: api.AppArmorProfileTypeUnconfined},
			},
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			config := &KubernetesConfig{
				PodSecurityContext: tt.podSecurityContext,
			}
			actual := config.GetPodSecurityContext()
			assert.Equal(t, tt.expectedPodSecurityContext, actual)
		})
	}
}

func TestKubernetesPodSpecContents(t *testing.T) {
	tests := map[string]struct {
		patchPath     string
		patchContents string
		patchType     KubernetesPodSpecPatchType

		expectedContents string
		expectedType     KubernetesPodSpecPatchType
		expectedErr      error
	}{
		"yaml to json": {
			patchContents:    `hostname: "test"`,
			expectedContents: `{"hostname":"test"}`,
			expectedType:     PatchTypeStrategicMergePatchType,
		},
		"json without format to json": {
			patchContents:    `{"hostname":"test"}`,
			expectedContents: `{"hostname":"test"}`,
			expectedType:     PatchTypeStrategicMergePatchType,
		},
		"json to json": {
			patchContents:    `{"hostname": {"test": "value"}}`,
			expectedContents: `{"hostname":{"test":"value"}}`,
			expectedType:     PatchTypeStrategicMergePatchType,
		},
		"invalid json": {
			patchContents: `{"hostname": {{}"test": "value"}}`,
			expectedType:  PatchTypeStrategicMergePatchType,
			expectedErr:   errPatchConversion,
		},
		"invalid yaml": {
			patchContents: `[invalid yaml`,
			expectedErr:   errPatchConversion,
		},
		"missing file": {
			patchPath:   "missing/file",
			expectedErr: errPatchFileFail,
		},
		"patch_path and patch ambiguous": {
			patchPath:     "missing/file",
			patchContents: `{"hostname": {"test": "value"}}`,
			expectedErr:   errPatchAmbiguous,
		},
		"explicit patch type": {
			patchContents:    `hostname: "test"`,
			patchType:        PatchTypeMergePatchType,
			expectedContents: `{"hostname":"test"}`,
			expectedType:     PatchTypeMergePatchType,
		},
	}

	for tn, tc := range tests {
		t.Run(tn, func(t *testing.T) {
			s := KubernetesPodSpec{
				PatchPath: tc.patchPath,
				Patch:     tc.patchContents,
				PatchType: tc.patchType,
			}
			patchBytes, patchType, err := s.PodSpecPatch()
			if tc.expectedErr != nil {
				require.ErrorIs(t, err, tc.expectedErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.expectedContents, string(patchBytes))
				assert.Equal(t, tc.expectedType, patchType)
			}
		})
	}
}

func TestContainerSecurityCapabilities(t *testing.T) {
	tests := map[string]struct {
		getCapabilitiesFn    func(c *KubernetesConfig) *api.Capabilities
		expectedCapabilities *api.Capabilities
	}{
		"container add": {
			getCapabilitiesFn: func(c *KubernetesConfig) *api.Capabilities {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					Capabilities: &KubernetesContainerCapabilities{
						Add: []api.Capability{"SYS_TIME"},
					},
				}).Capabilities
			},
			expectedCapabilities: &api.Capabilities{
				Add:  []api.Capability{"SYS_TIME"},
				Drop: nil,
			},
		},
		"container drop": {
			getCapabilitiesFn: func(c *KubernetesConfig) *api.Capabilities {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					Capabilities: &KubernetesContainerCapabilities{
						Drop: []api.Capability{"SYS_TIME"},
					},
				}).Capabilities
			},
			expectedCapabilities: &api.Capabilities{
				Add:  nil,
				Drop: []api.Capability{"SYS_TIME"},
			},
		},
		"container add and drop": {
			getCapabilitiesFn: func(c *KubernetesConfig) *api.Capabilities {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					Capabilities: &KubernetesContainerCapabilities{
						Add:  []api.Capability{"SYS_TIME"},
						Drop: []api.Capability{"SYS_TIME"},
					},
				}).Capabilities
			},
			expectedCapabilities: &api.Capabilities{
				Add:  []api.Capability{"SYS_TIME"},
				Drop: []api.Capability{"SYS_TIME"},
			},
		},
		"container empty": {
			getCapabilitiesFn: func(c *KubernetesConfig) *api.Capabilities {
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{}).Capabilities
			},
		},
		"container when capAdd and capDrop exist": {
			getCapabilitiesFn: func(c *KubernetesConfig) *api.Capabilities {
				c.CapAdd = []string{"add"}
				c.CapDrop = []string{"drop"}
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{}).Capabilities
			},
			expectedCapabilities: &api.Capabilities{
				Add:  []api.Capability{"add"},
				Drop: []api.Capability{"drop"},
			},
		},
		"container when capAdd and container capabilities exist": {
			getCapabilitiesFn: func(c *KubernetesConfig) *api.Capabilities {
				c.CapAdd = []string{"add"}
				c.CapDrop = []string{"drop"}
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					Capabilities: &KubernetesContainerCapabilities{
						Add: []api.Capability{"add container"},
					},
				}).Capabilities
			},
			expectedCapabilities: &api.Capabilities{
				Add:  []api.Capability{"add container"},
				Drop: []api.Capability{"drop"},
			},
		},
		"container when capDrop and container capabilities exist": {
			getCapabilitiesFn: func(c *KubernetesConfig) *api.Capabilities {
				c.CapAdd = []string{"add"}
				c.CapDrop = []string{"drop"}
				return c.GetContainerSecurityContext(KubernetesContainerSecurityContext{
					Capabilities: &KubernetesContainerCapabilities{
						Drop: []api.Capability{"drop container"},
					},
				}).Capabilities
			},
			expectedCapabilities: &api.Capabilities{
				Add:  []api.Capability{"add"},
				Drop: []api.Capability{"drop container"},
			},
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			config := new(KubernetesConfig)
			c := tt.getCapabilitiesFn(config)
			assert.Equal(t, tt.expectedCapabilities, c)
		})
	}
}

func TestGetCapabilities(t *testing.T) {
	tests := map[string]struct {
		defaultCapDrop     []string
		capAdd             []string
		capDrop            []string
		assertCapabilities func(t *testing.T, a *api.Capabilities)
	}{
		"no data provided": {
			assertCapabilities: func(t *testing.T, a *api.Capabilities) {
				assert.Nil(t, a)
			},
		},
		"only default_cap_drop provided": {
			defaultCapDrop: []string{"CAP_1", "CAP_2"},
			assertCapabilities: func(t *testing.T, a *api.Capabilities) {
				require.NotNil(t, a)
				assert.Empty(t, a.Add)
				assert.Len(t, a.Drop, 2)
				assert.Contains(t, a.Drop, api.Capability("CAP_1"))
				assert.Contains(t, a.Drop, api.Capability("CAP_2"))
			},
		},
		"only custom cap_add provided": {
			capAdd: []string{"CAP_1", "CAP_2"},
			assertCapabilities: func(t *testing.T, a *api.Capabilities) {
				require.NotNil(t, a)
				assert.Len(t, a.Add, 2)
				assert.Contains(t, a.Add, api.Capability("CAP_1"))
				assert.Contains(t, a.Add, api.Capability("CAP_2"))
				assert.Empty(t, a.Drop)
			},
		},
		"only custom cap_drop provided": {
			capDrop: []string{"CAP_1", "CAP_2"},
			assertCapabilities: func(t *testing.T, a *api.Capabilities) {
				require.NotNil(t, a)
				assert.Empty(t, a.Add)
				assert.Len(t, a.Drop, 2)
				assert.Contains(t, a.Drop, api.Capability("CAP_1"))
				assert.Contains(t, a.Drop, api.Capability("CAP_2"))
			},
		},
		"default_cap_drop and custom cap_drop sums": {
			defaultCapDrop: []string{"CAP_1", "CAP_2"},
			capDrop:        []string{"CAP_3", "CAP_4"},
			assertCapabilities: func(t *testing.T, a *api.Capabilities) {
				require.NotNil(t, a)
				assert.Empty(t, a.Add)
				assert.Len(t, a.Drop, 4)
				assert.Contains(t, a.Drop, api.Capability("CAP_1"))
				assert.Contains(t, a.Drop, api.Capability("CAP_2"))
				assert.Contains(t, a.Drop, api.Capability("CAP_3"))
				assert.Contains(t, a.Drop, api.Capability("CAP_4"))
			},
		},
		"default_cap_drop and custom cap_drop duplicate": {
			defaultCapDrop: []string{"CAP_1", "CAP_2"},
			capDrop:        []string{"CAP_2", "CAP_3"},
			assertCapabilities: func(t *testing.T, a *api.Capabilities) {
				require.NotNil(t, a)
				assert.Empty(t, a.Add)
				assert.Len(t, a.Drop, 3)
				assert.Contains(t, a.Drop, api.Capability("CAP_1"))
				assert.Contains(t, a.Drop, api.Capability("CAP_2"))
				assert.Contains(t, a.Drop, api.Capability("CAP_3"))
			},
		},
		"default_cap_drop and custom cap_add intersect": {
			defaultCapDrop: []string{"CAP_1", "CAP_2"},
			capAdd:         []string{"CAP_2", "CAP_3"},
			assertCapabilities: func(t *testing.T, a *api.Capabilities) {
				require.NotNil(t, a)
				assert.Len(t, a.Add, 2)
				assert.Contains(t, a.Add, api.Capability("CAP_2"))
				assert.Contains(t, a.Add, api.Capability("CAP_3"))
				assert.Len(t, a.Drop, 1)
				assert.Contains(t, a.Drop, api.Capability("CAP_1"))
			},
		},
		"default_cap_drop and custom cap_add intersect and cap_drop forces": {
			defaultCapDrop: []string{"CAP_1", "CAP_2"},
			capAdd:         []string{"CAP_2", "CAP_3"},
			capDrop:        []string{"CAP_2", "CAP_4"},
			assertCapabilities: func(t *testing.T, a *api.Capabilities) {
				require.NotNil(t, a)
				assert.Len(t, a.Add, 1)
				assert.Contains(t, a.Add, api.Capability("CAP_3"))
				assert.Len(t, a.Drop, 3)
				assert.Contains(t, a.Drop, api.Capability("CAP_1"))
				assert.Contains(t, a.Drop, api.Capability("CAP_2"))
				assert.Contains(t, a.Drop, api.Capability("CAP_4"))
			},
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			c := KubernetesConfig{
				CapAdd:  tt.capAdd,
				CapDrop: tt.capDrop,
			}

			tt.assertCapabilities(t, c.getCapabilities(tt.defaultCapDrop))
		})
	}
}

func TestKubernetesTerminationPeriod(t *testing.T) {
	tests := map[string]struct {
		cfg                                      KubernetesConfig
		expectedPodTerminationGracePeriodSeconds *int64
		expectedCleanupGracePeriodSeconds        *int64
	}{
		"all default values": {
			cfg:                                      KubernetesConfig{},
			expectedPodTerminationGracePeriodSeconds: nil,
			expectedCleanupGracePeriodSeconds:        nil,
		},
		"all specified": {
			cfg: KubernetesConfig{
				PodTerminationGracePeriodSeconds: new(int64(3)),
				CleanupGracePeriodSeconds:        new(int64(5)),
			},
			expectedPodTerminationGracePeriodSeconds: new(int64(3)),
			expectedCleanupGracePeriodSeconds:        new(int64(5)),
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			assert.EqualValues(
				t,
				tt.expectedPodTerminationGracePeriodSeconds,
				tt.cfg.PodTerminationGracePeriodSeconds,
			)
			assert.EqualValues(
				t,
				tt.expectedCleanupGracePeriodSeconds,
				tt.cfg.CleanupGracePeriodSeconds,
			)
		})
	}
}

func TestConfig_SaveConfig(t *testing.T) {
	const (
		configFileName = "config-file"
	)

	oldTime := time.Now().Add(-1 * time.Hour)

	cs := NewMockConfigSaver(t)
	cs.On("Save", configFileName, mock.Anything).Return(nil).Once()

	c := new(Config)
	c.ModTime = oldTime
	c.ConfigSaver = cs

	err := c.SaveConfig(configFileName)
	require.NoError(t, err)

	assert.NotEqual(t, oldTime, c.ModTime, "Expected ModTime field of Config struct to be updated")
}

func TestConfig_Masked(t *testing.T) {
	tests := map[string]struct {
		input    *Config
		expected *Config
	}{
		"nil runner": {
			input: &Config{
				Runners: nil,
			},
			expected: &Config{
				Runners: nil,
			},
		},
		"runner token": {
			input: &Config{
				Runners: []*RunnerConfig{
					nil,
					{
						RunnerCredentials: RunnerCredentials{
							Token: "some token",
						},
					},
				},
			},
			expected: &Config{
				Runners: []*RunnerConfig{
					nil,
					{
						RunnerCredentials: RunnerCredentials{
							Token: "[MASKED]",
						},
					},
				},
			},
		},
		"kubernetes bearer token": {
			input: &Config{
				Runners: []*RunnerConfig{
					nil,
					{
						RunnerSettings: RunnerSettings{
							Kubernetes: nil,
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Kubernetes: &KubernetesConfig{
								BearerToken: "some bearer token",
							},
						},
					},
				},
			},
			expected: &Config{
				Runners: []*RunnerConfig{
					nil,
					{
						RunnerSettings: RunnerSettings{
							Kubernetes: nil,
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Kubernetes: &KubernetesConfig{
								BearerToken: "[MASKED]",
							},
						},
					},
				},
			},
		},
		"cache s3 access key": {
			input: &Config{
				Runners: []*RunnerConfig{
					nil,
					{
						RunnerSettings: RunnerSettings{
							Cache: nil,
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								S3: nil,
							},
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								S3: &cacheconfig.CacheS3Config{
									AccessKey: "some access key",
								},
							},
						},
					},
				},
			},
			expected: &Config{
				Runners: []*RunnerConfig{
					nil,
					{
						RunnerSettings: RunnerSettings{
							Cache: nil,
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								S3: nil,
							},
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								S3: &cacheconfig.CacheS3Config{
									AccessKey: "[MASKED]",
								},
							},
						},
					},
				},
			},
		},
		"cache s3 secret key": {
			input: &Config{
				Runners: []*RunnerConfig{
					nil,
					{
						RunnerSettings: RunnerSettings{
							Cache: nil,
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								S3: nil,
							},
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								S3: &cacheconfig.CacheS3Config{
									SecretKey: "some secret key",
								},
							},
						},
					},
				},
			},
			expected: &Config{
				Runners: []*RunnerConfig{
					nil,
					{
						RunnerSettings: RunnerSettings{
							Cache: nil,
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								S3: nil,
							},
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								S3: &cacheconfig.CacheS3Config{
									SecretKey: "[MASKED]",
								},
							},
						},
					},
				},
			},
		},
		"cache s3 session token": {
			input: &Config{
				Runners: []*RunnerConfig{
					nil,
					{
						RunnerSettings: RunnerSettings{
							Cache: nil,
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								S3: nil,
							},
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								S3: &cacheconfig.CacheS3Config{
									SessionToken: "some session token",
								},
							},
						},
					},
				},
			},
			expected: &Config{
				Runners: []*RunnerConfig{
					nil,
					{
						RunnerSettings: RunnerSettings{
							Cache: nil,
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								S3: nil,
							},
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								S3: &cacheconfig.CacheS3Config{
									SessionToken: "[MASKED]",
								},
							},
						},
					},
				},
			},
		},
		"cache gcs private key": {
			input: &Config{
				Runners: []*RunnerConfig{
					nil,
					{
						RunnerSettings: RunnerSettings{
							Cache: nil,
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								GCS: nil,
							},
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								GCS: &cacheconfig.CacheGCSConfig{
									CacheGCSCredentials: cacheconfig.CacheGCSCredentials{
										PrivateKey: "some private key",
									},
								},
							},
						},
					},
				},
			},
			expected: &Config{
				Runners: []*RunnerConfig{
					nil,
					{
						RunnerSettings: RunnerSettings{
							Cache: nil,
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								S3: nil,
							},
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								GCS: &cacheconfig.CacheGCSConfig{
									CacheGCSCredentials: cacheconfig.CacheGCSCredentials{
										PrivateKey: "[MASKED]",
									},
								},
							},
						},
					},
				},
			},
		},
		"cache gcs universe domain": {
			input: &Config{
				Runners: []*RunnerConfig{
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								GCS: &cacheconfig.CacheGCSConfig{
									BucketName:     "test-bucket",
									UniverseDomain: "googleapis.com",
								},
							},
						},
					},
				},
			},
			expected: &Config{
				Runners: []*RunnerConfig{
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								GCS: &cacheconfig.CacheGCSConfig{
									BucketName:     "test-bucket",
									UniverseDomain: "googleapis.com",
								},
							},
						},
					},
				},
			},
		},
		"cache azure account key": {
			input: &Config{
				Runners: []*RunnerConfig{
					nil,
					{
						RunnerSettings: RunnerSettings{
							Cache: nil,
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								S3: nil,
							},
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								Azure: &cacheconfig.CacheAzureConfig{
									CacheAzureCredentials: cacheconfig.CacheAzureCredentials{
										AccountKey: "some account key",
									},
								},
							},
						},
					},
				},
			},
			expected: &Config{
				Runners: []*RunnerConfig{
					nil,
					{
						RunnerSettings: RunnerSettings{
							Cache: nil,
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								S3: nil,
							},
						},
					},
					{
						RunnerSettings: RunnerSettings{
							Cache: &cacheconfig.Config{
								Azure: &cacheconfig.CacheAzureConfig{
									CacheAzureCredentials: cacheconfig.CacheAzureCredentials{
										AccountKey: "[MASKED]",
									},
								},
							},
						},
					},
				},
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := tt.input.Masked()
			assert.NoError(t, err)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestConfig_GetCleanupResourcesTimeout(t *testing.T) {
	tests := map[string]struct {
		config      string
		expected    time.Duration
		expectError bool
	}{
		"negative value": {
			config: `
[[runners]]
	name = "negative value"
	executor = "kubernetes"
	[runners.kubernetes]
		cleanup_resources_timeout = "-5m"`,
			expected: KubernetesCleanupResourcesTimeout,
		},
		"zero value": {
			config: `
[[runners]]
	name = "zero value"
	executor = "kubernetes"
	[runners.kubernetes]
		cleanup_resources_timeout = "0m"`,
			expected: KubernetesCleanupResourcesTimeout,
		},
		"no value": {
			config: `
[[runners]]
	name = "no value"
	executor = "kubernetes"
	[runners.kubernetes]`,
			expected: KubernetesCleanupResourcesTimeout,
		},
		"valid value": {
			config: `
[[runners]]
	name = "valid value"
	executor = "kubernetes"
	[runners.kubernetes]
		cleanup_resources_timeout = "3m"`,
			expected: 3 * time.Minute,
		},
		"invalid value": {
			config: `
[[runners]]
	name = "invalid value"
	executor = "kubernetes"
	[runners.kubernetes]
		cleanup_resources_timeout = "nothing"`,
			expected:    KubernetesCleanupResourcesTimeout,
			expectError: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := NewConfig()
			_, e := toml.Decode(tt.config, cfg)
			if tt.expectError {
				assert.Error(t, e)
				return
			}
			assert.Equal(t, tt.expected.Seconds(), cfg.Runners[0].Kubernetes.GetCleanupResourcesTimeout().Seconds())
		})
	}
}

func Test_Docker_UserIsAllowed(t *testing.T) {
	tests := map[string]struct {
		user, runnerUser string
		allowedUsers     []string
		want             bool
	}{
		"no allowed users, neither specified":     {want: true},
		"no allowed users, runner user specified": {runnerUser: "baba", want: true},
		"no allowed users, job user specified":    {user: "baba", want: true},
		"no allowed users, both specified":        {runnerUser: "baba", user: "yaga", want: false},

		"allowed users, neither specified":     {allowedUsers: []string{"baba"}, want: true},
		"allowed users, runner user specified": {allowedUsers: []string{"baba"}, runnerUser: "yaga", want: true},
		"allowed users, job user specified":    {allowedUsers: []string{"baba"}, runnerUser: "yaga", user: "baba", want: true},
		"allowed users, both specified":        {allowedUsers: []string{"baba"}, runnerUser: "yaga", user: "yaga", want: false},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := DockerConfig{
				User:         tt.runnerUser,
				AllowedUsers: tt.allowedUsers,
			}

			assert.Equal(t, tt.want, cfg.IsUserAllowed(tt.user))
		})
	}
}

func Test_Kubernetes_GroupIsAllowed(t *testing.T) {
	tests := map[string]struct {
		group         string
		allowedGroups []string
		expectError   bool
	}{
		"no allowed groups":                           {group: "1000", allowedGroups: nil, expectError: false},
		"exact match":                                 {group: "1000", allowedGroups: []string{"1000"}, expectError: false},
		"exact match fails":                           {group: "1000", allowedGroups: []string{"1001"}, expectError: true},
		"multiple groups":                             {group: "1000", allowedGroups: []string{"1000", "1001"}, expectError: false},
		"empty group allowed":                         {group: "", allowedGroups: []string{"1000"}, expectError: false},
		"non-numeric group rejected":                  {group: "wheel", expectError: true},
		"root group blocked by default":               {group: "0", expectError: true},
		"root group explicitly allowed":               {group: "0", allowedGroups: []string{"0", "1000"}, expectError: false},
		"root group explicitly blocked":               {group: "0", allowedGroups: []string{"1000", "1001"}, expectError: true},
		"root group bypass via 00":                    {group: "00", expectError: true},
		"root group bypass via 000":                   {group: "000", expectError: true},
		"root group bypass via -0":                    {group: "-0", expectError: true},
		"root group via 00 explicitly allowed":        {group: "00", allowedGroups: []string{"0"}, expectError: false},
		"root group via 000 explicitly allowed":       {group: "000", allowedGroups: []string{"0"}, expectError: false},
		"root group via 0 with 00 in allowlist":       {group: "0", allowedGroups: []string{"00"}, expectError: false},
		"numeric group with mixed allowlist match":    {group: "1000", allowedGroups: []string{"wheel", "1000"}, expectError: false},
		"numeric group with mixed allowlist no match": {group: "1000", allowedGroups: []string{"wheel", "1001"}, expectError: true},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := KubernetesConfig{
				AllowedGroups: tt.allowedGroups,
			}

			err := cfg.IsGroupAllowed(tt.group)
			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func Test_Kubernetes_UserIsAllowed(t *testing.T) {
	tests := map[string]struct {
		user         string
		allowedUsers []string
		expectError  bool
	}{
		"empty user":                                 {user: "", expectError: false},
		"no allowed users specified":                 {user: "1000", expectError: false},
		"user in allowed list":                       {user: "1000", allowedUsers: []string{"1000", "1001"}, expectError: false},
		"user not in allowed list":                   {user: "1002", allowedUsers: []string{"1000", "1001"}, expectError: true},
		"single user allowed list":                   {user: "1000", allowedUsers: []string{"1000"}, expectError: false},
		"single user not in list":                    {user: "1001", allowedUsers: []string{"1000"}, expectError: true},
		"non-numeric user rejected":                  {user: "nobody", expectError: true},
		"root user blocked by default":               {user: "0", expectError: true},
		"root user explicitly allowed":               {user: "0", allowedUsers: []string{"0", "1000"}, expectError: false},
		"root user explicitly blocked":               {user: "0", allowedUsers: []string{"1000", "1001"}, expectError: true},
		"root user bypass via 00":                    {user: "00", expectError: true},
		"root user bypass via 000":                   {user: "000", expectError: true},
		"root user bypass via -0":                    {user: "-0", expectError: true},
		"root user via 00 explicitly allowed":        {user: "00", allowedUsers: []string{"0"}, expectError: false},
		"root user via 000 explicitly allowed":       {user: "000", allowedUsers: []string{"0"}, expectError: false},
		"root user via 0 with 00 in allowlist":       {user: "0", allowedUsers: []string{"00"}, expectError: false},
		"numeric user with mixed allowlist match":    {user: "1000", allowedUsers: []string{"wheel", "1000"}, expectError: false},
		"numeric user with mixed allowlist no match": {user: "1000", allowedUsers: []string{"wheel", "1001"}, expectError: true},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := KubernetesConfig{
				AllowedUsers: tt.allowedUsers,
			}

			err := cfg.IsUserAllowed(tt.user)
			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestLoadConfig(t *testing.T) {
	// A pinned helper key must be absolute on the test OS: LoadConfig validates
	// the allowlist and a POSIX path is not absolute on Windows.
	pinnedGcloud, err := filepath.Abs("docker-credential-gcloud")
	require.NoError(t, err)

	tests := map[string]struct {
		config         string
		validateConfig func(t *testing.T, config *Config)
		assertError    func(t *testing.T, err error)
	}{
		"parse defaults": {
			config: ``,
			validateConfig: func(t *testing.T, config *Config) {
				require.Equal(t, 0, len(config.Runners))
				require.Equal(t, 15*time.Minute, *config.ConnectionMaxAge)
			},
		},
		"connection max age set": {
			config: `connection_max_age = "1s"`,
			validateConfig: func(t *testing.T, config *Config) {
				require.Equal(t, 0, len(config.Runners))
				require.Equal(t, 1*time.Second, *config.ConnectionMaxAge)
			},
		},
		"invalid labels": {
			config: `[labels]  # Global defaults
  "invalid/key" = "valid_value"

[[runners]]
  name = "labels-test"
  [runners.labels]  # Runner-specific data
    env = "prod"
`,
			assertError: func(t *testing.T, err error) {
				assert.ErrorIs(t, err, ErrInvalidLabelKey)
			},
		},
		"valid labels": {
			config: `
concurrent = 1

[labels]
  "env" = "prod"
  test = "value"
  test_label = "value"
  test-label = "value"
  "test.label" = "value"

[[runners]]
  name = "labels-test"

  [runners.labels]
    "shard" = "default"
    test = "override"
    test_label = "override"
    "test-label" = "override"
    "test.label" = "override"
`,
			validateConfig: func(t *testing.T, config *Config) {
				globalLabels := Labels{
					"env":        "prod",
					"test":       "value",
					"test_label": "value",
					"test.label": "value",
					"test-label": "value",
				}

				runnerLabels := Labels{
					"shard":      "default",
					"test":       "override",
					"test_label": "override",
					"test.label": "override",
					"test-label": "override",
				}

				computedLabels := Labels{
					"env":        "prod",
					"shard":      "default",
					"test":       "override",
					"test_label": "override",
					"test.label": "override",
					"test-label": "override",
				}

				assert.Equal(t, globalLabels, config.Labels)
				if assert.GreaterOrEqual(t, len(config.Runners), 1) {
					assert.Equal(t, runnerLabels, config.Runners[0].Labels)
					assert.Equal(t, computedLabels, config.Runners[0].ComputedLabels())
				}
			},
		},
		"allowed docker credential helpers": {
			config: fmt.Sprintf(`
[[runners]]
  name = "cred-helpers-test"
  [runners.allowed_docker_credential_helpers]
    "ecr-login" = ["*.dkr.ecr.*.amazonaws.com"]
    '%s' = ["europe-docker.pkg.dev/**"]
    # An IPv6 pattern needs escaped brackets, which a TOML basic string rejects.
    "ipv6-helper" = ['\[2001:db8::1\]:5000']
`, pinnedGcloud),
			validateConfig: func(t *testing.T, config *Config) {
				require.Len(t, config.Runners, 1)
				assert.Equal(t, map[string][]string{
					"ecr-login":   {"*.dkr.ecr.*.amazonaws.com"},
					pinnedGcloud:  {"europe-docker.pkg.dev/**"},
					"ipv6-helper": {`\[2001:db8::1\]:5000`},
				}, config.Runners[0].AllowedDockerCredentialHelpers)
			},
		},
		"IPv6 credential helper pattern in a TOML basic string": {
			config: `
[[runners]]
  name = "cred-helpers-basic-string"
  [runners.allowed_docker_credential_helpers]
    "ipv6-helper" = ["\[2001:db8::1\]:5000"]
`,
			assertError: func(t *testing.T, err error) {
				// A basic string has no "\[" escape, so the brackets an IPv6
				// pattern needs are only expressible in a literal string.
				assert.ErrorContains(t, err, "invalid escape in string")
			},
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			tempFile, err := os.CreateTemp(t.TempDir(), "test_config")
			require.NoError(t, err)
			defer tempFile.Close()

			_, err = tempFile.WriteString(tt.config)
			require.NoError(t, err)

			cfg := NewConfig()
			err = cfg.LoadConfig(tempFile.Name())

			if tt.assertError != nil {
				tt.assertError(t, err)
				return
			}

			assert.NoError(t, err)

			if tt.validateConfig != nil {
				tt.validateConfig(t, cfg)
			}
		})
	}
}

func TestLoadConfig_StepRunnerImageDeprecation(t *testing.T) {
	const image = "example.invalid/step-runner:custom"
	const warning = "The step_runner_image setting is deprecated and has no effect. Remove it from your runner configuration."

	tests := map[string]struct {
		setting          string
		extraRunner      bool
		expectedImage    string
		expectedWarnings int
	}{
		"omitted": {},
		"empty": {
			setting: `step_runner_image = ""`,
		},
		"configured": {
			setting:          fmt.Sprintf("step_runner_image = %q", image),
			expectedImage:    image,
			expectedWarnings: 1,
		},
		"mixed runners": {
			setting:          fmt.Sprintf("step_runner_image = %q", image),
			extraRunner:      true,
			expectedImage:    image,
			expectedWarnings: 1,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			logger := logrus.StandardLogger()
			previousHooks := logger.ReplaceHooks(make(logrus.LevelHooks))
			t.Cleanup(func() { logger.ReplaceHooks(previousHooks) })
			hook := logrustest.NewGlobal()

			config := "[[runners]]\nname = \"configured-runner\"\n" + tc.setting + "\n"
			if tc.extraRunner {
				config += "[[runners]]\nname = \"unconfigured-runner\"\n"
			}
			configFile := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(configFile, []byte(config), 0o600))

			cfg := NewConfig()
			for range 2 {
				hook.Reset()
				require.NoError(t, cfg.LoadConfig(configFile))
				require.NotEmpty(t, cfg.Runners)
				assert.Equal(t, tc.expectedImage, cfg.Runners[0].StepRunnerImage)

				var warnings []*logrus.Entry
				for _, entry := range hook.AllEntries() {
					assert.NotContains(t, entry.Message, image)
					if entry.Level == logrus.WarnLevel && entry.Message == warning {
						warnings = append(warnings, entry)
						assert.Equal(t, "configured-runner", entry.Data["runner_name"])
					}
				}
				assert.Len(t, warnings, tc.expectedWarnings)
			}
		})
	}
}

func TestLoadConfig_ConcurrencyAlias(t *testing.T) {
	tests := map[string]struct {
		configContent      string
		expectedConcurrent int
		expectedLimit      int
		expectedWarnings   []string
	}{
		"global concurrency alias mapped to Concurrent": {
			configContent: `
concurrency = 2
[[runners]]
  name = "runner-1"
  url = "https://gitlab.example.com"
  token = "token-1"
`,
			expectedConcurrent: 2,
			expectedLimit:      0,
		},
		"runner concurrency alias mapped to Limit": {
			configContent: `
concurrent = 4
[[runners]]
  name = "runner-1"
  url = "https://gitlab.example.com"
  token = "token-1"
  concurrency = 1
`,
			expectedConcurrent: 4,
			expectedLimit:      1,
		},
		"both global and runner concurrency aliases mapped": {
			configContent: `
concurrency = 3
[[runners]]
  name = "runner-1"
  url = "https://gitlab.example.com"
  token = "token-1"
  concurrency = 1
`,
			expectedConcurrent: 3,
			expectedLimit:      1,
		},
		"canonical concurrent and limit take precedence": {
			configContent: `
concurrent = 5
concurrency = 2
[[runners]]
  name = "runner-1"
  url = "https://gitlab.example.com"
  token = "${TEST_RUNNER_TOKEN}"
  limit = 3
  concurrency = 1
`,
			expectedConcurrent: 5,
			expectedLimit:      3,
			expectedWarnings: []string{
				"Both 'concurrent' and 'concurrency' are defined in config.toml; 'concurrent' takes precedence",
				"Both 'limit' and 'concurrency' are defined for runner; 'limit' takes precedence",
			},
		},
		"explicit limit = 0 takes precedence over concurrency alias": {
			configContent: `
concurrent = 5
[[runners]]
  name = "runner-1"
  url = "https://gitlab.example.com"
  token = "${TEST_RUNNER_TOKEN}"
  limit = 0
  concurrency = 3
`,
			expectedConcurrent: 5,
			expectedLimit:      0,
			expectedWarnings: []string{
				"Both 'limit' and 'concurrency' are defined for runner; 'limit' takes precedence",
			},
		},
		"runner concurrency alias set to 0": {
			configContent: `
concurrent = 5
[[runners]]
  name = "runner-1"
  url = "https://gitlab.example.com"
  token = "${TEST_RUNNER_TOKEN}"
  concurrency = 0
`,
			expectedConcurrent: 5,
			expectedLimit:      0,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TEST_RUNNER_TOKEN", "glrt-real-token-123456")
			hook := logrustest.NewGlobal()
			t.Cleanup(func() { logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks)) })

			tempFile, err := os.CreateTemp(t.TempDir(), "test_config_*.toml")
			require.NoError(t, err)
			defer tempFile.Close()

			_, err = tempFile.WriteString(tc.configContent)
			require.NoError(t, err)

			cfg := NewConfig()
			err = cfg.LoadConfig(tempFile.Name())
			require.NoError(t, err)

			assert.Equal(t, tc.expectedConcurrent, cfg.Concurrent)
			require.Len(t, cfg.Runners, 1)
			assert.Equal(t, tc.expectedLimit, cfg.Runners[0].Limit)

			var msgs []string
			for _, entry := range hook.AllEntries() {
				if entry.Level == logrus.WarnLevel {
					msgs = append(msgs, entry.Message)
					if entry.Message == "Both 'limit' and 'concurrency' are defined for runner; 'limit' takes precedence" {
						assert.Equal(t, helpers.ShortenToken("glrt-real-token-123456"), entry.Data["runner"])
					}
				}
			}
			assert.Equal(t, tc.expectedWarnings, msgs)
		})
	}
}

func TestLoadConfig_ConcurrencyAlias_InlineRunners(t *testing.T) {
	configContent := `
concurrent = 4
runners = [
  {name = "runner-a", url = "https://gitlab.example.com", token = "token-1", concurrency = 3},
  {name = "runner-b", url = "https://gitlab.example.com", token = "token-2", limit = 0}
]
`
	hook := logrustest.NewGlobal()
	t.Cleanup(func() { logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks)) })

	tempFile, err := os.CreateTemp(t.TempDir(), "test_config_*.toml")
	require.NoError(t, err)
	defer tempFile.Close()

	_, err = tempFile.WriteString(configContent)
	require.NoError(t, err)

	cfg := NewConfig()
	err = cfg.LoadConfig(tempFile.Name())
	require.NoError(t, err)

	assert.Equal(t, 4, cfg.Concurrent)
	require.Len(t, cfg.Runners, 2)
	assert.Equal(t, 3, cfg.Runners[0].Limit)
	assert.Equal(t, 0, cfg.Runners[1].Limit)

	var msgs []string
	for _, entry := range hook.AllEntries() {
		if entry.Level == logrus.WarnLevel {
			msgs = append(msgs, entry.Message)
		}
	}
	assert.Empty(t, msgs)
}

func TestLoadConfig_ConcurrencyAlias_InlineRunnersExplicitLimitZero(t *testing.T) {
	configContent := `
concurrent = 4
runners = [
  {name = "runner-a", url = "https://gitlab.example.com", token = "token-1"},
  {name = "runner-b", url = "https://gitlab.example.com", token = "token-2", limit = 0, concurrency = 3}
]
`

	tempFile := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(tempFile, []byte(configContent), 0o600))

	cfg := NewConfig()
	require.NoError(t, cfg.LoadConfig(tempFile))

	require.Len(t, cfg.Runners, 2)
	assert.Equal(t, 0, cfg.Runners[0].Limit)
	assert.Equal(t, 0, cfg.Runners[1].Limit)
}

func TestLoadRunners_ConcurrencyAliasWithoutMeta(t *testing.T) {
	cfg := NewConfig()
	cfg.Runners = []*RunnerConfig{
		{Name: "alias-only", RunnerSettings: RunnerSettings{Executor: "shell"}, Concurrency: 2},
		{Name: "both", RunnerSettings: RunnerSettings{Executor: "shell"}, Limit: 4, Concurrency: 2},
	}

	require.NoError(t, cfg.loadRunners(nil))

	assert.Equal(t, 2, cfg.Runners[0].Limit)
	assert.Equal(t, 4, cfg.Runners[1].Limit)
	assert.Zero(t, cfg.Runners[0].Concurrency)
	assert.Zero(t, cfg.Runners[1].Concurrency)
}

func TestSaveConfig_NoConcurrencyKey(t *testing.T) {
	hook := logrustest.NewGlobal()
	t.Cleanup(func() { logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks)) })

	tempFile, err := os.CreateTemp(t.TempDir(), "test_config_*.toml")
	require.NoError(t, err)
	defer tempFile.Close()

	initialConfig := `
concurrency = 3
[[runners]]
  name = "runner-1"
  url = "https://gitlab.example.com"
  token = "token-1"
  concurrency = 2
  [runners.docker]
    image = "alpine"
[[runners]]
  name = "runner-2"
  url = "https://gitlab.example.com"
  token = "token-2"
  limit = 4
`
	_, err = tempFile.WriteString(initialConfig)
	require.NoError(t, err)

	cfg := NewConfig()
	err = cfg.LoadConfig(tempFile.Name())
	require.NoError(t, err)

	err = cfg.SaveConfig(tempFile.Name())
	require.NoError(t, err)

	savedBytes, err := os.ReadFile(tempFile.Name())
	require.NoError(t, err)
	assert.NotContains(t, string(savedBytes), "concurrency")

	reloadedCfg := NewConfig()
	err = reloadedCfg.LoadConfig(tempFile.Name())
	require.NoError(t, err)
	assert.Equal(t, 3, reloadedCfg.Concurrent)
	require.Len(t, reloadedCfg.Runners, 2)
	assert.Equal(t, 2, reloadedCfg.Runners[0].Limit)
	assert.Equal(t, 4, reloadedCfg.Runners[1].Limit)

	var msgs []string
	for _, entry := range hook.AllEntries() {
		if entry.Level == logrus.WarnLevel {
			msgs = append(msgs, entry.Message)
		}
	}
	assert.Empty(t, msgs)
}

func TestLoadConfig_ExpandsEnvironmentVariables(t *testing.T) {
	t.Setenv("TEST_RUNNER_URL", "https://gitlab.example.com")
	t.Setenv("TEST_RUNNER_TOKEN_1", "glrt-token-one")
	t.Setenv("TEST_RUNNER_TOKEN_2", "glrt-token-two")
	t.Setenv("TEST_RUNNER_API_URL", "https://api.internal.example.com")

	configContent := `
[[runners]]
  name = "runner-1"
  url = "$TEST_RUNNER_URL"
  token = "${TEST_RUNNER_TOKEN_1}"

[[runners]]
  name = "runner-2"
  url = "${TEST_RUNNER_URL}"
  token = "$TEST_RUNNER_TOKEN_2"

[[runners]]
  name = "runner-literal"
  url = "https://literal.example.com"
  token = "glrt-literal-token"

[[runners]]
  name = "runner-api-url"
  url = "https://literal.example.com"
  api_url = "${TEST_RUNNER_API_URL}"
  token = "glrt-literal-token"
`

	tempFile, err := os.CreateTemp(t.TempDir(), "test_config")
	require.NoError(t, err)
	defer tempFile.Close()

	_, err = tempFile.WriteString(configContent)
	require.NoError(t, err)

	cfg := NewConfig()
	err = cfg.LoadConfig(tempFile.Name())
	require.NoError(t, err)

	require.Len(t, cfg.Runners, 4)

	// runner-1: both $VAR and ${VAR} syntax should work
	assert.Equal(t, "https://gitlab.example.com", cfg.Runners[0].URL)
	assert.Equal(t, "glrt-token-one", cfg.Runners[0].Token)

	// runner-2: same expansion
	assert.Equal(t, "https://gitlab.example.com", cfg.Runners[1].URL)
	assert.Equal(t, "glrt-token-two", cfg.Runners[1].Token)

	// runner-literal: literal values should remain unchanged
	assert.Equal(t, "https://literal.example.com", cfg.Runners[2].URL)
	assert.Equal(t, "glrt-literal-token", cfg.Runners[2].Token)

	assert.Equal(t, "https://api.internal.example.com", cfg.Runners[3].APIURL)
	assert.Equal(t, "https://api.internal.example.com", cfg.Runners[3].GetAPIURL())
	assert.Equal(t, "https://literal.example.com", cfg.Runners[3].GetURL())
}

func TestLoadConfig_APIURLExpandsToEmpty(t *testing.T) {
	t.Setenv("TEST_RUNNER_UNSET_API_URL", "")

	tempFile, err := os.CreateTemp(t.TempDir(), "test_config")
	require.NoError(t, err)
	defer tempFile.Close()

	_, err = tempFile.WriteString(`
[[runners]]
  name = "runner"
  url = "https://gitlab.example.com"
  api_url = "${TEST_RUNNER_UNSET_API_URL}"
  token = "glrt-token"
`)
	require.NoError(t, err)

	hook := logrustest.NewGlobal()
	t.Cleanup(func() { logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks)) })

	cfg := NewConfig()
	require.NoError(t, cfg.LoadConfig(tempFile.Name()))

	require.Len(t, cfg.Runners, 1)
	assert.Equal(t, "", cfg.Runners[0].APIURL)
	assert.Equal(t, "https://gitlab.example.com", cfg.Runners[0].GetAPIURL())

	var warnings []string
	for _, e := range hook.AllEntries() {
		if e.Level == logrus.WarnLevel {
			warnings = append(warnings, e.Message)
		}
	}
	assert.Contains(t, warnings, "api_url expanded to an empty string; falling back to url for API requests")
}

func TestLoadConfig_JobRouterURL(t *testing.T) {
	writeConfig := func(t *testing.T, content string) string {
		tempFile, err := os.CreateTemp(t.TempDir(), "test_config")
		require.NoError(t, err)
		t.Cleanup(func() { _ = tempFile.Close() })
		_, err = tempFile.WriteString(content)
		require.NoError(t, err)
		return tempFile.Name()
	}

	t.Run("is read, expands environment variables and is logged", func(t *testing.T) {
		t.Setenv("TEST_RUNNER_JOB_ROUTER_HOST", "kas-internal.example.com")
		hook := logrustest.NewGlobal()
		t.Cleanup(func() { logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks)) })

		cfg := NewConfig()
		require.NoError(t, cfg.LoadConfig(writeConfig(t, `
[[runners]]
  name = "runner"
  url = "https://gitlab.example.com"
  job_router_url = "grpcs://${TEST_RUNNER_JOB_ROUTER_HOST}:8150"
  token = "glrt-token"
`)))
		require.Len(t, cfg.Runners, 1)
		assert.Equal(t, "grpcs://kas-internal.example.com:8150", cfg.Runners[0].JobRouterURL)

		var logged []string
		for _, e := range hook.AllEntries() {
			if e.Level == logrus.InfoLevel && e.Data["job_router_url"] == "grpcs://kas-internal.example.com:8150" {
				logged = append(logged, e.Message)
			}
		}
		assert.Equal(t, []string{"job_router_url is set; connecting to it instead of the Job Router address GitLab advertises"}, logged)
	})

	t.Run("warns when it expands to an empty string", func(t *testing.T) {
		t.Setenv("TEST_RUNNER_UNSET_JOB_ROUTER_URL", "")
		hook := logrustest.NewGlobal()
		t.Cleanup(func() { logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks)) })

		cfg := NewConfig()
		require.NoError(t, cfg.LoadConfig(writeConfig(t, `
[[runners]]
  name = "runner"
  url = "https://gitlab.example.com"
  job_router_url = "${TEST_RUNNER_UNSET_JOB_ROUTER_URL}"
  token = "glrt-token"
`)))
		require.Len(t, cfg.Runners, 1)
		assert.Equal(t, "", cfg.Runners[0].JobRouterURL)

		var warnings []string
		for _, e := range hook.AllEntries() {
			if e.Level == logrus.WarnLevel {
				warnings = append(warnings, e.Message)
			}
		}
		assert.Contains(t, warnings, "job_router_url expanded to an empty string; using the Job Router URL GitLab advertises")
	})

	t.Run("rejects a scheme the router client cannot dial", func(t *testing.T) {
		cfg := NewConfig()
		err := cfg.LoadConfig(writeConfig(t, `
[[runners]]
  name = "runner"
  url = "https://gitlab.example.com"
  job_router_url = "https://kas.example.com:8150"
  token = "glrt-token"
`))
		require.Error(t, err)
		assert.ErrorContains(t, err, "job_router_url")
		assert.ErrorContains(t, err, `unsupported scheme "https"`)
	})

	t.Run("rejects a URL without a host", func(t *testing.T) {
		for _, value := range []string{"grpc://", "grpc://:8150"} {
			cfg := NewConfig()
			err := cfg.LoadConfig(writeConfig(t, `
[[runners]]
  name = "runner"
  url = "https://gitlab.example.com"
  job_router_url = "`+value+`"
  token = "glrt-token"
`))
			require.Error(t, err, value)
			assert.ErrorContains(t, err, "job_router_url")
			assert.ErrorContains(t, err, "missing host")
		}
	})
}

func TestLoadConfig_SentryDSNFromEnv(t *testing.T) {
	writeConfig := func(t *testing.T, content string) string {
		tempFile, err := os.CreateTemp(t.TempDir(), "test_config")
		require.NoError(t, err)
		t.Cleanup(func() { _ = tempFile.Close() })

		_, err = tempFile.WriteString(content)
		require.NoError(t, err)

		return tempFile.Name()
	}

	t.Run("uses SENTRY_DSN when not set in config", func(t *testing.T) {
		t.Setenv("SENTRY_DSN", "https://from-env@sentry.example.com/1")

		cfg := NewConfig()
		require.NoError(t, cfg.LoadConfig(writeConfig(t, "concurrent = 1\n")))

		require.NotNil(t, cfg.SentryDSN)
		assert.Equal(t, "https://from-env@sentry.example.com/1", *cfg.SentryDSN)
	})

	t.Run("config value takes precedence over SENTRY_DSN", func(t *testing.T) {
		t.Setenv("SENTRY_DSN", "https://from-env@sentry.example.com/1")

		cfg := NewConfig()
		require.NoError(t, cfg.LoadConfig(writeConfig(t,
			`sentry_dsn = "https://from-config@sentry.example.com/2"`+"\n")))

		require.NotNil(t, cfg.SentryDSN)
		assert.Equal(t, "https://from-config@sentry.example.com/2", *cfg.SentryDSN)
	})

	t.Run("empty SENTRY_DSN still overrides unset config", func(t *testing.T) {
		t.Setenv("SENTRY_DSN", "")

		cfg := NewConfig()
		require.NoError(t, cfg.LoadConfig(writeConfig(t, "concurrent = 1\n")))

		require.NotNil(t, cfg.SentryDSN)
		assert.Equal(t, "", *cfg.SentryDSN)
	})

	t.Run("unset SENTRY_DSN leaves config nil", func(t *testing.T) {
		if original, ok := os.LookupEnv("SENTRY_DSN"); ok {
			t.Cleanup(func() { os.Setenv("SENTRY_DSN", original) })
		}
		os.Unsetenv("SENTRY_DSN")

		cfg := NewConfig()
		require.NoError(t, cfg.LoadConfig(writeConfig(t, "concurrent = 1\n")))

		assert.Nil(t, cfg.SentryDSN)
	})
}

func Test_CommandLineFlags(t *testing.T) {
	tests := map[string]struct {
		env           map[string]string
		args          []string
		expectedError bool
		verifyArgs    func(t *testing.T, config *RunnerConfig)
	}{
		"Kubernetes host aliases": {
			args: []string{
				"--request-concurrency",
				"10",
				"--kubernetes-host_aliases",
				`[{"ip":"192.168.1.100","hostnames":["myservice.local"]},{"ip":"192.168.1.101","hostnames":["otherservice.local"]}]`,
			},
			verifyArgs: func(t *testing.T, config *RunnerConfig) {
				assert.Equal(t, 10, config.RequestConcurrency)
				assert.Len(t, config.Kubernetes.HostAliases, 2)
				assert.Equal(t, "192.168.1.100", config.Kubernetes.HostAliases[0].IP)
				assert.Len(t, config.Kubernetes.HostAliases[0].Hostnames, 1)
				assert.Equal(t, "myservice.local", config.Kubernetes.HostAliases[0].Hostnames[0])
				assert.Len(t, config.Kubernetes.HostAliases[1].Hostnames, 1)
				assert.Equal(t, "otherservice.local", config.Kubernetes.HostAliases[1].Hostnames[0])
			},
		},
		"Bad Kubernetes host aliases": {
			args: []string{
				"--kubernetes-host_aliases",
				"{ bad",
			},
			expectedError: true,
		},
		"Docker pull policy repeated": {
			args: []string{
				"--docker-pull-policy", "always",
				"--docker-pull-policy", "if-not-present",
			},
			verifyArgs: func(t *testing.T, config *RunnerConfig) {
				assert.Equal(t, StringOrArray{"always", "if-not-present"}, config.Docker.PullPolicy)
			},
		},
		"Docker pull policy comma separated": {
			args: []string{
				"--docker-pull-policy", "always,if-not-present",
			},
			verifyArgs: func(t *testing.T, config *RunnerConfig) {
				assert.Equal(t, StringOrArray{"always", "if-not-present"}, config.Docker.PullPolicy)
			},
		},
		"Docker pull policy from environment and flag": {
			env: map[string]string{
				"DOCKER_PULL_POLICY": "always",
			},
			args: []string{
				"--docker-pull-policy", "if-not-present",
			},
			verifyArgs: func(t *testing.T, config *RunnerConfig) {
				assert.Equal(t, StringOrArray{"always", "if-not-present"}, config.Docker.PullPolicy)
			},
		},
		"Kubernetes pull policy repeated": {
			args: []string{
				"--kubernetes-pull-policy", "always",
				"--kubernetes-pull-policy", "if-not-present",
			},
			verifyArgs: func(t *testing.T, config *RunnerConfig) {
				assert.Equal(t, StringOrArray{"always", "if-not-present"}, config.Kubernetes.PullPolicy)
			},
		},
	}

	// Loop across tests
	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			// A pull policy exported in the shell running the tests would be
			// added to the expected lists. t.Setenv restores it afterwards.
			for _, key := range []string{"DOCKER_PULL_POLICY", "KUBERNETES_PULL_POLICY"} {
				t.Setenv(key, "")
				require.NoError(t, os.Unsetenv(key))
			}
			for key, value := range tt.env {
				t.Setenv(key, value)
			}

			config := &RunnerConfig{}
			flags := clihelpers.GetFlagsFromStruct(config)
			flagSet := flag.NewFlagSet("test-flags", flag.ContinueOnError)
			for _, f := range flags {
				f.Apply(flagSet)
			}

			err := flagSet.Parse(tt.args)

			if tt.expectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				if tt.verifyArgs != nil {
					tt.verifyArgs(t, config)
				}
			}
		})
	}
}

func TestConfig_SaveConfig_CustomBuildDir(t *testing.T) {
	tests := map[string]struct {
		customBuildDir    CustomBuildDir
		expectedTomlRE    string
		notExpectedTomlRE string
	}{
		"not explicitly set": {
			customBuildDir:    CustomBuildDir{},
			notExpectedTomlRE: "custom_build_dir",
		},
		"explicitly enabled": {
			customBuildDir: CustomBuildDir{Enabled: new(true)},
			expectedTomlRE: `(?m)\[runners\.custom_build_dir\]\n\s+enabled = true\n`,
		},
		"explicitly disabled": {
			customBuildDir: CustomBuildDir{Enabled: new(false)},
			expectedTomlRE: `(?m)\[runners\.custom_build_dir\]\n\s+enabled = false\n`,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			cs := NewMockConfigSaver(t)
			cs.On("Save", "", mock.MatchedBy(func(b []byte) bool {
				tomlBlob := string(b)
				if e := test.expectedTomlRE; e != "" {
					assert.Regexp(t, e, tomlBlob)
				}
				if ne := test.notExpectedTomlRE; ne != "" {
					assert.NotRegexp(t, ne, tomlBlob)
				}
				return true
			})).Return(nil).Once()

			c := &Config{
				ConfigSaver: cs,
				Runners: []*RunnerConfig{
					{
						Name: name,
						RunnerSettings: RunnerSettings{
							CustomBuildDir: test.customBuildDir,
						},
					},
				},
			}

			err := c.SaveConfig("")
			require.NoError(t, err)
		})
	}
}

func TestRunnerByName(t *testing.T) {
	examples := map[string]struct {
		runners       []*RunnerConfig
		runnerName    string
		expectedIndex int
		expectedError error
	}{
		"finds runner by name": {
			runners: []*RunnerConfig{
				{
					Name: "runner1",
				},
				{
					Name: "runner2",
				},
			},
			runnerName:    "runner2",
			expectedIndex: 1,
		},
		"does not find non-existent runner": {
			runners: []*RunnerConfig{
				{
					Name: "runner1",
				},
				{
					Name: "runner2",
				},
			},
			runnerName:    "runner3",
			expectedIndex: -1,
			expectedError: fmt.Errorf("could not find a runner with the name 'runner3'"),
		},
	}

	for tn, tt := range examples {
		t.Run(tn, func(t *testing.T) {
			config := &Config{
				Runners: tt.runners,
			}

			runner, err := config.RunnerByName(tt.runnerName)
			if tt.expectedIndex == -1 {
				assert.Nil(t, runner)
			} else {
				assert.Equal(t, tt.runners[tt.expectedIndex], runner)
			}
			assert.Equal(t, tt.expectedError, err)
		})
	}
}

func TestRunnerByToken(t *testing.T) {
	examples := map[string]struct {
		runners       []*RunnerConfig
		runnerToken   string
		expectedIndex int
		expectedError error
	}{
		"finds runner by token": {
			runners: []*RunnerConfig{
				{
					RunnerCredentials: RunnerCredentials{
						Token: "runner1",
					},
				},
				{
					RunnerCredentials: RunnerCredentials{
						Token: "runner2",
					},
				},
			},
			runnerToken:   "runner2",
			expectedIndex: 1,
		},
		"does not find non-existent runner authentication token": {
			runners: []*RunnerConfig{
				{
					RunnerCredentials: RunnerCredentials{
						Token: "runner1",
					},
				},
				{
					RunnerCredentials: RunnerCredentials{
						Token: "runner2",
					},
				},
			},
			runnerToken:   "runner3",
			expectedIndex: -1,
			expectedError: fmt.Errorf("could not find a runner with the token 'runner3'"),
		},
	}

	for tn, tt := range examples {
		t.Run(tn, func(t *testing.T) {
			config := &Config{
				Runners: tt.runners,
			}

			runner, err := config.RunnerByToken(tt.runnerToken)
			if tt.expectedIndex == -1 {
				assert.Nil(t, runner)
			} else {
				assert.Equal(t, tt.runners[tt.expectedIndex], runner)
			}
			assert.Equal(t, tt.expectedError, err)
		})
	}
}

func TestRunnerByURLAndID(t *testing.T) {
	examples := map[string]struct {
		runners       []*RunnerConfig
		runnerURL     string
		runnerID      int64
		expectedIndex int
		expectedError error
	}{
		"finds runner by name": {
			runners: []*RunnerConfig{
				{
					RunnerCredentials: RunnerCredentials{
						ID:  1,
						URL: "https://gitlab1.example.com/",
					},
				},
				{
					RunnerCredentials: RunnerCredentials{
						ID:  2,
						URL: "https://gitlab1.example.com/",
					},
				},
			},
			runnerURL:     "https://gitlab1.example.com/",
			runnerID:      1,
			expectedIndex: 0,
		},
		"does not find runner with wrong ID": {
			runners: []*RunnerConfig{
				{
					RunnerCredentials: RunnerCredentials{
						ID:  1,
						URL: "https://gitlab1.example.com/",
					},
				},
				{
					RunnerCredentials: RunnerCredentials{
						ID:  2,
						URL: "https://gitlab1.example.com/",
					},
				},
			},
			runnerURL:     "https://gitlab1.example.com/",
			runnerID:      3,
			expectedIndex: -1,
			expectedError: fmt.Errorf(`could not find a runner with the URL "https://gitlab1.example.com/" and ID 3`),
		},
		"does not find runner with wrong URL": {
			runners: []*RunnerConfig{
				{
					RunnerCredentials: RunnerCredentials{
						ID:  1,
						URL: "https://gitlab1.example.com/",
					},
				},
				{
					RunnerCredentials: RunnerCredentials{
						ID:  2,
						URL: "https://gitlab1.example.com/",
					},
				},
			},
			runnerURL:     "https://gitlab2.example.com/",
			runnerID:      1,
			expectedIndex: -1,
			expectedError: fmt.Errorf(`could not find a runner with the URL "https://gitlab2.example.com/" and ID 1`),
		},
	}

	for tn, tt := range examples {
		t.Run(tn, func(t *testing.T) {
			config := &Config{
				Runners: tt.runners,
			}

			runner, err := config.RunnerByURLAndID(tt.runnerURL, tt.runnerID)
			if tt.expectedIndex == -1 {
				assert.Nil(t, runner)
			} else {
				assert.Equal(t, tt.runners[tt.expectedIndex], runner)
			}
			assert.Equal(t, tt.expectedError, err)
		})
	}
}

func TestRunnerByNameAndToken(t *testing.T) {
	examples := map[string]struct {
		runners       []*RunnerConfig
		runnerName    string
		runnerToken   string
		expectedIndex int
		expectedError error
	}{
		"finds runner by name and token": {
			runners: []*RunnerConfig{
				{
					Name: "runner1",
					RunnerCredentials: RunnerCredentials{
						Token: "token1",
					},
				},
				{
					Name: "runner2",
					RunnerCredentials: RunnerCredentials{
						Token: "token2",
					},
				},
			},
			runnerName:    "runner1",
			runnerToken:   "token1",
			expectedIndex: 0,
		},
		"does not find runner with wrong name": {
			runners: []*RunnerConfig{
				{
					Name: "runner1",
					RunnerCredentials: RunnerCredentials{
						Token: "token1",
					},
				},
				{
					Name: "runner2",
					RunnerCredentials: RunnerCredentials{
						Token: "token2",
					},
				},
			},
			runnerName:    "runner3",
			runnerToken:   "token1",
			expectedIndex: -1,
			expectedError: fmt.Errorf(`could not find a runner with the Name 'runner3' and Token 'token1'`),
		},
		"does not find runner with wrong token": {
			runners: []*RunnerConfig{
				{
					Name: "runner1",
					RunnerCredentials: RunnerCredentials{
						Token: "token1",
					},
				},
				{
					Name: "runner2",
					RunnerCredentials: RunnerCredentials{
						Token: "token2",
					},
				},
			},
			runnerName:    "runner1",
			runnerToken:   "token3",
			expectedIndex: -1,
			expectedError: fmt.Errorf(`could not find a runner with the Name 'runner1' and Token 'token3'`),
		},
	}

	for tn, tt := range examples {
		t.Run(tn, func(t *testing.T) {
			config := &Config{
				Runners: tt.runners,
			}

			runner, err := config.RunnerByNameAndToken(tt.runnerName, tt.runnerToken)
			if tt.expectedIndex == -1 {
				assert.Nil(t, runner)
			} else {
				assert.Equal(t, tt.runners[tt.expectedIndex], runner)
			}
			assert.Equal(t, tt.expectedError, err)
		})
	}
}

func TestRunnerConfig_String_DoesNotLeakToken(t *testing.T) {
	const token = "glrt-ABCDEF1234567890-secret-part"
	cfg := &RunnerConfig{Name: "my-runner"}
	cfg.URL = "https://gitlab.com"
	cfg.Token = token

	assert.NotContains(t, cfg.String(), token)
	assert.Contains(t, cfg.String(), "token="+helpers.ShortenToken(token))
}

func TestRunnerConfig_Formatting_DoesNotLeakToken(t *testing.T) {
	const token = "glrt-ABCDEF1234567890-secret-part"
	cfg := RunnerConfig{Name: "my-runner"}
	cfg.URL = "https://gitlab.com"
	cfg.Token = token

	for _, verb := range []string{"%v", "%+v", "%s", "%#v"} {
		for name, arg := range map[string]any{"value": cfg, "pointer": &cfg} {
			t.Run(verb+" "+name, func(t *testing.T) {
				out := fmt.Sprintf(verb, arg)
				assert.NotContains(t, out, token)
				assert.Contains(t, out, "token="+helpers.ShortenToken(token))
			})
		}
	}
}

func TestRunnerByNameAndToken_ErrorDoesNotLeakToken(t *testing.T) {
	const token = "glrt-ABCDEF1234567890-secret-part"
	cfg := &RunnerConfig{Name: "my-runner"}
	cfg.URL = "https://gitlab.com"
	cfg.Token = token

	_, err := (&Config{Runners: []*RunnerConfig{cfg}}).RunnerByNameAndToken("wrong-name", token)

	require.Error(t, err)
	assert.NotContains(t, err.Error(), token)
	assert.Contains(t, err.Error(), "Token '"+helpers.ShortenToken(token)+"'")
}

func TestRunnerSettings_ComputeLabels(t *testing.T) {
	tests := map[string]struct {
		runnerWorkerLabels        Labels
		initialRunnerWorkerLabels Labels
		globalDefaults            Labels
		expectedResult            Labels
	}{
		"nil labels and nil computed with empty global defaults": {
			runnerWorkerLabels: nil,
			globalDefaults:     Labels{},
			expectedResult:     Labels{},
		},
		"nil labels and nil computed with global defaults": {
			runnerWorkerLabels: nil,
			globalDefaults:     Labels{"env": "prod", "team": "backend"},
			expectedResult:     Labels{"env": "prod", "team": "backend"},
		},
		"empty labels with global defaults": {
			runnerWorkerLabels: Labels{},
			globalDefaults:     Labels{"env": "prod", "team": "backend"},
			expectedResult:     Labels{"env": "prod", "team": "backend"},
		},
		"runner labels override global defaults": {
			runnerWorkerLabels: Labels{"env": "staging", "region": "us-west"},
			globalDefaults:     Labels{"env": "prod", "team": "backend"},
			expectedResult:     Labels{"env": "staging", "team": "backend", "region": "us-west"},
		},
		"runner labels only, no global defaults": {
			runnerWorkerLabels: Labels{"custom": "value", "runner": "specific"},
			expectedResult:     Labels{"custom": "value", "runner": "specific"},
		},
		"existing computed labels are overwritten": {
			runnerWorkerLabels:        Labels{"env": "staging"},
			initialRunnerWorkerLabels: Labels{"old": "value", "env": "dev"},
			globalDefaults:            Labels{"team": "backend"},
			expectedResult:            Labels{"env": "staging", "team": "backend"},
		},
		"nil global defaults with existing labels": {
			runnerWorkerLabels: Labels{"runner": "test"},
			globalDefaults:     nil,
			expectedResult:     Labels{"runner": "test"},
		},
		"complex scenario with multiple overrides": {
			runnerWorkerLabels: Labels{"env": "staging", "version": "1.2.3", "team": "frontend"},
			globalDefaults:     Labels{"env": "prod", "team": "backend", "region": "us-east", "cost-center": "eng"},
			expectedResult:     Labels{"env": "staging", "version": "1.2.3", "team": "frontend", "region": "us-east", "cost-center": "eng"},
		},
		"empty string values in labels": {
			runnerWorkerLabels: Labels{"empty": "", "normal": "value"},
			globalDefaults:     Labels{"global": "default", "empty": "global-value"},
			expectedResult:     Labels{"global": "default", "empty": "", "normal": "value"},
		},
		"labels with special characters in key": {
			runnerWorkerLabels: Labels{"key-with-dashes": "value1", "key_with_underscores": "value2", "key.with.dots": "value3"},
			globalDefaults:     Labels{"key-with_different.characters": "value4"},
			expectedResult:     Labels{"key-with-dashes": "value1", "key_with_underscores": "value2", "key.with.dots": "value3", "key-with_different.characters": "value4"},
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			r := &RunnerSettings{
				Labels: tt.runnerWorkerLabels,
				labels: tt.initialRunnerWorkerLabels,
			}

			r.ComputeLabels(tt.globalDefaults)

			assert.Equal(t, tt.runnerWorkerLabels, r.Labels)
			assert.Equal(t, tt.expectedResult, r.labels, "computed labels should match expected result")
		})
	}
}

func TestRunnerSettings_ComputedLabels(t *testing.T) {
	tests := map[string]struct {
		computedLabels Labels
		expected       Labels
	}{
		"nil computed labels": {
			computedLabels: nil,
			expected:       nil,
		},
		"empty computed labels": {
			computedLabels: Labels{},
			expected:       Labels{},
		},
		"single label": {
			computedLabels: Labels{"env": "prod"},
			expected:       Labels{"env": "prod"},
		},
		"multiple labels": {
			computedLabels: Labels{"env": "prod", "team": "backend", "region": "us-west"},
			expected:       Labels{"env": "prod", "team": "backend", "region": "us-west"},
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			r := &RunnerSettings{
				labels: tt.computedLabels,
			}

			assert.Equal(t, tt.expected, r.ComputedLabels(), "ComputedLabels should return the labels field")
		})
	}
}

func TestRunnerSettings_CombineLabels_MultipleCalls(t *testing.T) {
	t.Run("multiple calls to ComputeLabels", func(t *testing.T) {
		r := &RunnerSettings{
			Labels: Labels{"runner": "test"},
		}

		// First call
		r.ComputeLabels(Labels{"env": "prod", "team": "backend"})
		expected1 := Labels{"env": "prod", "team": "backend", "runner": "test"}
		assert.Equal(t, expected1, r.ComputedLabels())

		// Second call with different global defaults
		r.ComputeLabels(Labels{"env": "staging", "region": "us-east"})
		expected2 := Labels{"env": "staging", "region": "us-east", "runner": "test"}
		assert.Equal(t, expected2, r.ComputedLabels())
	})
}

func TestConfig_Validate(t *testing.T) {
	tests := map[string]struct {
		globalLabels Labels
		runnerLabels Labels
		assertError  func(t *testing.T, err error)
	}{
		"all labels are valid": {
			globalLabels: Labels{
				"env": "production",
			},
			runnerLabels: Labels{
				"privileged": "true",
			},
		},
		"invalid global label key": {
			globalLabels: Labels{
				"test/key": "test_value",
			},
			assertError: func(t *testing.T, err error) {
				assert.ErrorIs(t, err, ErrInvalidLabelKey)
				assert.Contains(t, err.Error(), "lobal labels")
			},
		},
		"invalid global label value": {
			globalLabels: Labels{
				"test_key": "test/value",
			},
			assertError: func(t *testing.T, err error) {
				assert.ErrorIs(t, err, ErrInvalidLabelValue)
				assert.Contains(t, err.Error(), "lobal labels")
			},
		},
		"invalid runner label key": {
			runnerLabels: Labels{
				"test/key": "test_value",
			},
			assertError: func(t *testing.T, err error) {
				assert.ErrorIs(t, err, ErrInvalidLabelKey)
				assert.Contains(t, err.Error(), "runner-tested")
			},
		},
		"invalid runner label value": {
			runnerLabels: Labels{
				"test_key": "test/value",
			},
			assertError: func(t *testing.T, err error) {
				assert.ErrorIs(t, err, ErrInvalidLabelValue)
				assert.Contains(t, err.Error(), "runner-tested")
			},
		},
		"too many labels": {
			globalLabels: Labels{
				"one":       "1",
				"two":       "2",
				"three":     "3",
				"four":      "4",
				"five":      "5",
				"six":       "6",
				"seven":     "7",
				"eight":     "8",
				"nine":      "9",
				"ten":       "10",
				"eleven":    "11",
				"twelve":    "12",
				"thirteen":  "13",
				"fourteen":  "14",
				"fifteen":   "15",
				"sixteen":   "16",
				"seventeen": "17",
			},
			runnerLabels: Labels{
				"eighteen":     "18",
				"nineteen":     "19",
				"twenty":       "20",
				"twenty-one":   "21",
				"twenty-two":   "22",
				"twenty-three": "23",
				"twenty-four":  "24",
				"twenty-five":  "25",
				"twenty-six":   "26",
				"twenty-seven": "27",
				"twenty-eight": "28",
				"twenty-nine":  "29",
				"thirty":       "30",
				"thirty-one":   "31",
				"thirty-two":   "32",
				"thirty-three": "33",
				"thirty-four":  "34",
			},
			assertError: func(t *testing.T, err error) {
				assert.ErrorIs(t, err, ErrLabelsCountExceeded)
				assert.Contains(t, err.Error(), "runner-tested")
			},
		},
	}

	for tn, tc := range tests {
		t.Run(tn, func(t *testing.T) {
			c := &Config{
				Labels: tc.globalLabels,
				Runners: []*RunnerConfig{
					{
						Name: "runner-always-valid",
						RunnerSettings: RunnerSettings{
							Labels: Labels{
								"runner": "name",
							},
						},
					},
					{
						Name: "runner-tested",
						RunnerSettings: RunnerSettings{
							Labels: tc.runnerLabels,
						},
					},
				},
			}

			for _, r := range c.Runners {
				r.ComputeLabels(c.Labels)
			}

			assert.NoError(t, c.Runners[0].Validate())

			err := c.Validate()
			if tc.assertError == nil {
				assert.NoError(t, err)
				return
			}

			tc.assertError(t, err)
		})
	}
}

func TestArtifactConfig_GetUploadTimeout(t *testing.T) {
	tests := []struct {
		name     string
		config   ArtifactConfig
		expected time.Duration
	}{
		{
			name:     "default timeout when nil",
			config:   ArtifactConfig{UploadTimeout: nil},
			expected: time.Hour,
		},
		{
			name:     "custom timeout when set",
			config:   ArtifactConfig{UploadTimeout: &[]time.Duration{30 * time.Minute}[0]},
			expected: 30 * time.Minute,
		},
		{
			name:     "zero timeout when set to zero",
			config:   ArtifactConfig{UploadTimeout: &[]time.Duration{0}[0]},
			expected: 0,
		},
		{
			name:     "very large timeout",
			config:   ArtifactConfig{UploadTimeout: &[]time.Duration{24 * time.Hour}[0]},
			expected: 24 * time.Hour,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tt.config.GetUploadTimeout()
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestArtifactConfig_GetResponseHeaderTimeout(t *testing.T) {
	tests := []struct {
		name     string
		config   ArtifactConfig
		expected time.Duration
	}{
		{
			name:     "default timeout when nil",
			config:   ArtifactConfig{ResponseHeaderTimeout: nil},
			expected: 10 * time.Minute,
		},
		{
			name:     "custom timeout when set",
			config:   ArtifactConfig{ResponseHeaderTimeout: &[]time.Duration{5 * time.Minute}[0]},
			expected: 5 * time.Minute,
		},
		{
			name:     "zero timeout when set to zero",
			config:   ArtifactConfig{ResponseHeaderTimeout: &[]time.Duration{0}[0]},
			expected: 0,
		},
		{
			name:     "very large timeout",
			config:   ArtifactConfig{ResponseHeaderTimeout: &[]time.Duration{time.Hour}[0]},
			expected: time.Hour,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tt.config.GetResponseHeaderTimeout()
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestRunnerSettings_ArtifactConfig_Integration(t *testing.T) {
	tests := []struct {
		name           string
		tomlConfig     string
		expectedUpload time.Duration
		expectedHeader time.Duration
	}{
		{
			name: "default values when not specified",
			tomlConfig: `
				[[runners]]
				name = "test"
				url = "https://gitlab.example.com"
				token = "test-token"
			`,
			expectedUpload: time.Hour,
			expectedHeader: 10 * time.Minute,
		},
		{
			name: "custom values when specified",
			tomlConfig: `
				[[runners]]
				name = "test"
				url = "https://gitlab.example.com"
				token = "test-token"
				[runners.artifact]
				upload_timeout = "30m"
				response_header_timeout = "5m"
			`,
			expectedUpload: 30 * time.Minute,
			expectedHeader: 5 * time.Minute,
		},
		{
			name: "zero values",
			tomlConfig: `
				[[runners]]
				name = "test"
				url = "https://gitlab.example.com"
				token = "test-token"
				[runners.artifact]
				upload_timeout = "0s"
				response_header_timeout = "0s"
			`,
			expectedUpload: 0,
			expectedHeader: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var config Config
			err := toml.Unmarshal([]byte(tt.tomlConfig), &config)
			require.NoError(t, err)
			require.Len(t, config.Runners, 1)

			runner := config.Runners[0]
			assert.Equal(t, tt.expectedUpload, runner.Artifact.GetUploadTimeout())
			assert.Equal(t, tt.expectedHeader, runner.Artifact.GetResponseHeaderTimeout())
		})
	}
}

func TestRunnerConfig_ValidateMachineOptionsWithName(t *testing.T) {
	tests := map[string]struct {
		options      []string
		expectError  bool
		errorMessage string
	}{
		"valid options with %s": {
			options:     []string{"--option=%s", "--another=%s-suffix"},
			expectError: false,
		},
		"empty options": {
			options:     []string{},
			expectError: false,
		},
		"nil options": {
			options:     nil,
			expectError: false,
		},
		"nil machine config": {
			options:     nil,
			expectError: false,
		},
		"invalid option without %s": {
			options:      []string{"--option=value"},
			expectError:  true,
			errorMessage: `machine option with name "--option=value" must contain %s placeholder`,
		},
		"mixed valid and invalid": {
			options:      []string{"--valid=%s", "--invalid=value"},
			expectError:  true,
			errorMessage: `machine option with name "--invalid=value" must contain %s placeholder`,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			config := &RunnerConfig{
				RunnerSettings: RunnerSettings{
					Machine: &DockerMachine{
						MachineOptionsWithName: tc.options,
					},
				},
			}

			err := config.Validate()

			if tc.expectError {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.errorMessage)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestRunnerConfig_ValidateMachineWarmup(t *testing.T) {
	for _, fraction := range []float64{0, 0.5, 1} {
		config := &RunnerConfig{RunnerSettings: RunnerSettings{Machine: &DockerMachine{WarmupIdleFraction: fraction, WarmupReadyFraction: fraction}}}
		assert.NoError(t, config.Validate(), "fraction %v", fraction)
	}

	for name, machine := range map[string]*DockerMachine{
		"WarmupIdleFraction 1.5":  {WarmupIdleFraction: 1.5},
		"WarmupIdleFraction -0.1": {WarmupIdleFraction: -0.1},
		"WarmupReadyFraction 1.2": {WarmupReadyFraction: 1.2},
		"WarmupReadyFraction -1":  {WarmupReadyFraction: -1},
		"WarmupReadyFraction NaN": {WarmupReadyFraction: math.NaN()},
	} {
		err := (&RunnerConfig{RunnerSettings: RunnerSettings{Machine: machine}}).Validate()
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), name+" must be between 0")
	}

	assert.NoError(t, (&RunnerConfig{}).Validate())
}

func TestRunnerConfig_ValidateMachineCreationBreaker(t *testing.T) {
	validate := func(cb *DockerMachineCreationBreaker) error {
		return (&RunnerConfig{RunnerSettings: RunnerSettings{Machine: &DockerMachine{CreationBreaker: cb}}}).Validate()
	}

	assert.NoError(t, validate(nil))
	assert.NoError(t, validate(&DockerMachineCreationBreaker{Enabled: true}))
	assert.NoError(t, validate(&DockerMachineCreationBreaker{Enabled: true, Window: 10 * time.Second, Settle: time.Second}))
	assert.NoError(t, validate(&DockerMachineCreationBreaker{Enabled: false, Window: time.Second, Settle: time.Minute}), "not checked while disabled")

	err := validate(&DockerMachineCreationBreaker{Enabled: true, Window: 5 * time.Second})
	require.Error(t, err, "default settle equals the window")
	assert.Contains(t, err.Error(), "settle 5s must be shorter than window 5s")

	err = validate(&DockerMachineCreationBreaker{Enabled: true, Settle: 2 * time.Minute})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "settle 2m0s must be shorter than window 1m0s")
}

func TestRunnerConfig_ValidateAllowedDockerCredentialHelpers(t *testing.T) {
	tests := map[string]struct {
		allowlist    map[string][]string
		errorMessage string
	}{
		"nil":         {allowlist: nil},
		"empty":       {allowlist: map[string][]string{}},
		"valid":       {allowlist: map[string][]string{"ecr-login": {"*.dkr.ecr.*.amazonaws.com"}}},
		"invalid key": {allowlist: map[string][]string{"./x": {"*"}}, errorMessage: "validating allowed_docker_credential_helpers:"},
		"bad pattern": {allowlist: map[string][]string{"ecr-login": {"registry[.example.com"}}, errorMessage: "invalid registry pattern"},
		"no patterns": {allowlist: map[string][]string{"ecr-login": {}}, errorMessage: "at least one registry pattern"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			config := &RunnerConfig{
				RunnerSettings: RunnerSettings{AllowedDockerCredentialHelpers: tc.allowlist},
			}

			err := config.Validate()

			if tc.errorMessage != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.errorMessage)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestRunnerConfig_ValidateDockerMemory(t *testing.T) {
	tests := map[string]struct {
		docker       *DockerConfig
		errorMessage string
	}{
		"no docker config": {},
		"valid":            {docker: &DockerConfig{Memory: "1g", MemorySwap: "2g", MemoryReservation: "512m"}},
		"unlimited swap":   {docker: &DockerConfig{MemorySwap: "-1", ServiceMemorySwap: "-1"}},
		"negative memory":  {docker: &DockerConfig{Memory: "-1"}, errorMessage: "parsing docker memory"},
		"invalid service":  {docker: &DockerConfig{ServiceMemoryReservation: "1x"}, errorMessage: "parsing docker service_memory_reservation"},
		"overflow":         {docker: &DockerConfig{Memory: "99999999999g"}, errorMessage: `parsing docker memory: size "99999999999g" is too large`},
		"overflow at 2^63": {docker: &DockerConfig{ServiceMemorySwap: "8192p"}, errorMessage: "is too large"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			config := &RunnerConfig{RunnerSettings: RunnerSettings{Docker: tc.docker}}

			err := config.Validate()

			if tc.errorMessage != "" {
				assert.ErrorContains(t, err, "validating docker memory: ")
				assert.ErrorContains(t, err, tc.errorMessage)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestDockerConfig_GetMemorySwapUnlimited(t *testing.T) {
	c := &DockerConfig{MemorySwap: "-1", ServiceMemorySwap: "-1"}

	swap, err := c.GetMemorySwap()
	require.NoError(t, err)
	assert.Equal(t, int64(-1), swap)

	swap, err = c.GetServiceMemorySwap()
	require.NoError(t, err)
	assert.Equal(t, int64(-1), swap)
}

func TestParseVariable(t *testing.T) {
	v, err := parseVariable("key=value=value2")
	assert.NoError(t, err)
	assert.Equal(t, spec.Variable{Key: "key", Value: "value=value2"}, v)
}

func TestInvalidParseVariable(t *testing.T) {
	_, err := parseVariable("some_other_key")
	assert.Error(t, err)
}

func TestRunnerCredentials_HasToken(t *testing.T) {
	tests := map[string]struct {
		token string
		want  bool
	}{
		"valid token":      {token: "abc123", want: true},
		"empty string":     {token: "", want: false},
		"single space":     {token: " ", want: false},
		"multiple spaces":  {token: "   ", want: false},
		"tab character":    {token: "\t", want: false},
		"newline":          {token: "\n", want: false},
		"mixed whitespace": {token: " \t\n ", want: false},
		"surrounded token": {token: "  abc  ", want: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c := &RunnerCredentials{Token: tc.token}
			assert.Equal(t, tc.want, c.HasToken())
		})
	}
}

func TestRunnerCredentials_SameAs(t *testing.T) {
	tests := map[string]struct {
		c      *RunnerCredentials
		other  *RunnerCredentials
		result bool
	}{
		"same token and same URL": {
			c: &RunnerCredentials{
				URL:   "https://gitlab.com",
				Token: "token123",
			},
			other: &RunnerCredentials{
				URL:   "https://gitlab.com",
				Token: "token123",
			},
			result: true,
		},
		"same token but different URL": {
			c: &RunnerCredentials{
				URL:   "https://gitlab.com",
				Token: "token123",
			},
			other: &RunnerCredentials{
				URL:   "https://gitlab.example.com",
				Token: "token123",
			},
			result: false,
		},
		"different token but same URL": {
			c: &RunnerCredentials{
				URL:   "https://gitlab.com",
				Token: "token123",
			},
			other: &RunnerCredentials{
				URL:   "https://gitlab.com",
				Token: "token456",
			},
			result: false,
		},
		"different token and different URL": {
			c: &RunnerCredentials{
				URL:   "https://gitlab.com",
				Token: "token123",
			},
			other: &RunnerCredentials{
				URL:   "https://gitlab.example.com",
				Token: "token456",
			},
			result: false,
		},
		"same token, first URL is wildcard *": {
			c: &RunnerCredentials{
				URL:   "*",
				Token: "token123",
			},
			other: &RunnerCredentials{
				URL:   "https://gitlab.com",
				Token: "token123",
			},
			result: true,
		},
		"same token, second URL is wildcard *": {
			c: &RunnerCredentials{
				URL:   "https://gitlab.com",
				Token: "token123",
			},
			other: &RunnerCredentials{
				URL:   "*",
				Token: "token123",
			},
			result: true,
		},
		"same token, both URLs are wildcard *": {
			c: &RunnerCredentials{
				URL:   "*",
				Token: "token123",
			},
			other: &RunnerCredentials{
				URL:   "*",
				Token: "token123",
			},
			result: true,
		},
		"same token, first URL is empty": {
			c: &RunnerCredentials{
				URL:   "",
				Token: "token123",
			},
			other: &RunnerCredentials{
				URL:   "https://gitlab.com",
				Token: "token123",
			},
			result: true,
		},
		"same token, second URL is empty": {
			c: &RunnerCredentials{
				URL:   "https://gitlab.com",
				Token: "token123",
			},
			other: &RunnerCredentials{
				URL:   "",
				Token: "token123",
			},
			result: true,
		},
		"same token, both URLs are empty": {
			c: &RunnerCredentials{
				URL:   "",
				Token: "token123",
			},
			other: &RunnerCredentials{
				URL:   "",
				Token: "token123",
			},
			result: true,
		},
		"same token, empty and wildcard *": {
			c: &RunnerCredentials{
				URL:   "",
				Token: "token123",
			},
			other: &RunnerCredentials{
				URL:   "*",
				Token: "token123",
			},
			result: true,
		},
		"different token, first URL is wildcard *": {
			c: &RunnerCredentials{
				URL:   "*",
				Token: "token123",
			},
			other: &RunnerCredentials{
				URL:   "https://gitlab.com",
				Token: "token456",
			},
			result: false,
		},
		"different token, second URL is wildcard *": {
			c: &RunnerCredentials{
				URL:   "https://gitlab.com",
				Token: "token123",
			},
			other: &RunnerCredentials{
				URL:   "*",
				Token: "token456",
			},
			result: false,
		},
		"same token, URLs differ only by trailing slash": {
			c: &RunnerCredentials{
				URL:   "https://gitlab.com",
				Token: "token123",
			},
			other: &RunnerCredentials{
				URL:   "https://gitlab.com/",
				Token: "token123",
			},
			result: false,
		},
		"same token, URLs differ by protocol": {
			c: &RunnerCredentials{
				URL:   "http://gitlab.com",
				Token: "token123",
			},
			other: &RunnerCredentials{
				URL:   "https://gitlab.com",
				Token: "token123",
			},
			result: false,
		},
		"same token and URL, different api_url": {
			c: &RunnerCredentials{
				URL:    "https://gitlab.com",
				APIURL: "https://api.internal.example.com",
				Token:  "token123",
			},
			other: &RunnerCredentials{
				URL:   "https://gitlab.com",
				Token: "token123",
			},
			result: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			result := tt.c.SameAs(tt.other)
			assert.Equal(t, tt.result, result, "SameAs should return %v for this case", tt.result)
		})
	}
}

func TestRunnerCredentials_GetAPIURL(t *testing.T) {
	tests := map[string]struct {
		c              RunnerCredentials
		expectedAPIURL string
	}{
		"api_url unset": {
			c:              RunnerCredentials{URL: "https://gitlab.com"},
			expectedAPIURL: "https://gitlab.com",
		},
		"api_url set": {
			c:              RunnerCredentials{URL: "https://gitlab.com", APIURL: "https://api.internal.example.com"},
			expectedAPIURL: "https://api.internal.example.com",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.expectedAPIURL, tt.c.GetAPIURL())
			assert.Equal(t, "https://gitlab.com", tt.c.GetURL())
		})
	}
}

func TestRunnerCredentials_UniqueID_IgnoresAPIURL(t *testing.T) {
	withAPIURL := RunnerCredentials{URL: "https://gitlab.com", APIURL: "https://api.internal.example.com", Token: "token123"}
	withoutAPIURL := RunnerCredentials{URL: "https://gitlab.com", Token: "token123"}

	assert.Equal(t, withoutAPIURL.UniqueID(), withAPIURL.UniqueID())
}

func TestConfig_ValidateLogFieldSettings(t *testing.T) {
	tests := map[string]struct {
		schemaVersion  int
		dualEmitTarget int
		unset          bool
		expectError    string
	}{
		"unset (nil pointers)": {
			unset: true,
		},
		"defaults (0, 0)": {
			schemaVersion:  0,
			dualEmitTarget: 0,
		},
		"schema v1 only": {
			schemaVersion:  1,
			dualEmitTarget: 0,
		},
		"dual emit enabled (0, 1)": {
			schemaVersion:  0,
			dualEmitTarget: 1,
		},
		"schema v1 with dual emit v2": {
			schemaVersion:  1,
			dualEmitTarget: 2,
		},
		"schema v3 only": {
			schemaVersion:  3,
			dualEmitTarget: 0,
		},
		"negative schema version": {
			schemaVersion:  -1,
			dualEmitTarget: 0,
			expectError:    "log_field_schema_version must be >= 0",
		},
		"negative dual emit target": {
			schemaVersion:  0,
			dualEmitTarget: -1,
			expectError:    "log_field_dual_emit_target must be >= 0",
		},
		"dual emit equals schema version": {
			schemaVersion:  1,
			dualEmitTarget: 1,
			expectError:    "log_field_dual_emit_target (1) must be strictly greater than log_field_schema_version (1)",
		},
		"dual emit less than schema version": {
			schemaVersion:  2,
			dualEmitTarget: 1,
			expectError:    "log_field_dual_emit_target (1) must be strictly greater than log_field_schema_version (2)",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c := &Config{}
			if !tt.unset {
				schemaVersion := tt.schemaVersion
				dualEmitTarget := tt.dualEmitTarget
				c.LogFieldSchemaVersion = &schemaVersion
				c.LogFieldDualEmitTarget = &dualEmitTarget
			}

			err := c.Validate()
			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestResolvedLogFieldMapping(t *testing.T) {
	schemaVersion, dualEmitTarget := 1, 2

	tests := map[string]struct {
		config                 Config
		expectedSchemaVersion  int
		expectedDualEmitTarget int
	}{
		"both unset": {
			config: Config{},
		},
		"schema version only": {
			config:                Config{LogFieldSchemaVersion: &schemaVersion},
			expectedSchemaVersion: 1,
		},
		"dual emit target only": {
			config:                 Config{LogFieldDualEmitTarget: &dualEmitTarget},
			expectedDualEmitTarget: 2,
		},
		"both set": {
			config: Config{
				LogFieldSchemaVersion:  &schemaVersion,
				LogFieldDualEmitTarget: &dualEmitTarget,
			},
			expectedSchemaVersion:  1,
			expectedDualEmitTarget: 2,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			gotSchemaVersion, gotDualEmitTarget := tt.config.ResolvedLogFieldMapping()
			assert.Equal(t, tt.expectedSchemaVersion, gotSchemaVersion)
			assert.Equal(t, tt.expectedDualEmitTarget, gotDualEmitTarget)
		})
	}
}

func TestConfig_ValidateMachineBuckets(t *testing.T) {
	tests := map[string]struct {
		machine     *MachineConfig
		expectError string
	}{
		"no machine section": {},
		"unset buckets":      {machine: &MachineConfig{}},
		"increasing": {
			machine: &MachineConfig{
				CreationDurationSecondsBuckets:      []float64{10, 20, 40},
				CreationPhaseDurationSecondsBuckets: []float64{0.5, 1},
			},
		},
		"decreasing": {
			machine:     &MachineConfig{CreationDurationSecondsBuckets: []float64{10, 5}},
			expectError: "creation_duration_seconds_buckets must be strictly increasing",
		},
		"duplicate": {
			machine:     &MachineConfig{CreationPhaseDurationSecondsBuckets: []float64{1, 1, 2}},
			expectError: "creation_phase_duration_seconds_buckets must be strictly increasing",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			err := (&Config{Machine: tc.machine}).Validate()
			if tc.expectError == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tc.expectError)
		})
	}
}
