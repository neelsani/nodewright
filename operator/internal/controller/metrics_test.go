// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
//
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controller

import (
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/NVIDIA/nodewright/operator/api/nodewright/v1alpha1"
	"github.com/NVIDIA/nodewright/operator/internal/wrapper"
)

// gatherFamily returns the exported metric family by name, or nil if no series
// under that name has been written yet.
func gatherFamily(name string) *dto.MetricFamily {
	families, err := metrics.Registry.Gather()
	ExpectWithOffset(1, err).NotTo(HaveOccurred())

	for _, f := range families {
		if f.GetName() == name {
			return f
		}
	}
	return nil
}

// seriesFor returns the series in f whose labelKey equals want, or nil.
func seriesFor(f *dto.MetricFamily, labelKey, want string) *dto.Metric {
	if f == nil {
		return nil
	}
	for _, m := range f.GetMetric() {
		for _, l := range m.GetLabel() {
			if l.GetName() == labelKey && l.GetValue() == want {
				return m
			}
		}
	}
	return nil
}

// seriesMatching returns the series of the family called name that carry every
// label in want.
func seriesMatching(name string, want map[string]string) []*dto.Metric {
	f := gatherFamily(name)
	if f == nil {
		return nil
	}
	var matched []*dto.Metric
	for _, m := range f.GetMetric() {
		labels := make(map[string]string, len(m.GetLabel()))
		for _, l := range m.GetLabel() {
			labels[l.GetName()] = l.GetValue()
		}
		matches := true
		for k, v := range want {
			if labels[k] != v {
				matches = false
				break
			}
		}
		if matches {
			matched = append(matched, m)
		}
	}
	return matched
}

// gaugeValue returns the value of the one series of the family called name that
// carries every label in want.
func gaugeValue(name string, want map[string]string) float64 {
	matched := seriesMatching(name, want)
	ExpectWithOffset(1, matched).To(HaveLen(1), "series %s%v", name, want)
	return matched[0].GetGauge().GetValue()
}

type packageOnNode struct {
	state v1alpha1.State
	stage v1alpha1.Stage
}

// reportPass runs one ReportState over a NodeWright with a single package, one
// node per entry in onNodes, and the named compartments.
func reportPass(name string, pkg v1alpha1.PackageRef, onNodes []packageOnNode, compartments ...string) {
	nw := &v1alpha1.NodeWright{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.NodeWrightSpec{
			Packages: map[string]v1alpha1.Package{
				pkg.Name: {PackageRef: pkg, Image: "image"},
			},
		},
	}
	nodes := &skyhookNodes{
		skyhook:      wrapper.NewSkyhookWrapper(nw),
		compartments: make(map[string]*wrapper.Compartment),
	}
	for i, on := range onNodes {
		node, err := wrapper.NewSkyhookNode(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("node-%d", i)}}, nw)
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		ExpectWithOffset(1, node.Upsert(pkg, "image", on.state, on.stage, 1, "")).To(Succeed())
		nodes.nodes = append(nodes.nodes, node)
	}
	for _, c := range compartments {
		nodes.AddCompartment(c, wrapper.NewCompartmentWrapper(&v1alpha1.Compartment{
			Name:   c,
			Budget: v1alpha1.DeploymentBudget{Count: ptr(1)},
		}, nil))
	}
	nodes.ReportState()
}

func labelKeys(m *dto.Metric) []string {
	keys := make([]string, 0, len(m.GetLabel()))
	for _, l := range m.GetLabel() {
		keys = append(keys, l.GetName())
	}
	return keys
}

var _ = Describe("metrics dual publishing", func() {

	// Every metric exists twice for the deprecation window: the legacy skyhook_*
	// series and the current nodewright_* one. These specs are the guard that the
	// halves cannot drift, since a metric updated under one name and forgotten
	// under the other would surface only on a user's dashboard.

	It("publishes every registered metric under both prefixes, keyed by its own CR-name label", func() {
		const name = "dual-coverage-spec"

		// Drive every public setter so all 14 metrics have at least one series.
		SetSkyhookStatusMetrics(name, v1alpha1.StatusComplete, true)
		SetNodeStatusMetrics(name, v1alpha1.StatusComplete, 1)
		SetNodeTargetCountMetrics(name, 1)
		SetPackageStateMetrics(name, "pkg", "1.0.0", v1alpha1.StateComplete, 1)
		SetPackageStageMetrics(name, "pkg", "1.0.0", v1alpha1.StageApply, 1)
		SetPackageRestartsMetrics(name, "pkg", "1.0.0", 1)
		SetRolloutMetrics(name, "policy", "compartment", "fixed", v1alpha1.CompartmentStatus{})

		for _, m := range allMetrics {
			legacy := seriesFor(gatherFamily(legacyMetricPrefix+m.name), labelSkyhookName, name)
			Expect(legacy).NotTo(BeNil(),
				"legacy series %s%s missing; every metric must publish both names for the deprecation window",
				legacyMetricPrefix, m.name)

			current := seriesFor(gatherFamily(metricPrefix+m.name), labelNodeWrightName, name)
			Expect(current).NotTo(BeNil(),
				"current series %s%s missing", metricPrefix, m.name)

			Expect(labelKeys(legacy)).NotTo(ContainElement(labelNodeWrightName),
				"legacy series %s%s must keep the legacy label key only", legacyMetricPrefix, m.name)
			Expect(labelKeys(current)).NotTo(ContainElement(labelSkyhookName),
				"current series %s%s must not carry the legacy label key", metricPrefix, m.name)

			Expect(current.GetGauge().GetValue()).To(Equal(legacy.GetGauge().GetValue()),
				"both halves of %s must carry the same value", m.name)
		}
	})

	It("registers both halves of every metric", func() {
		for _, m := range allMetrics {
			Expect(m.collectors()).To(HaveLen(2))
			Expect(m.name).NotTo(BeEmpty())
		}
	})

	It("deletes both series together", func() {
		const name = "dual-delete-spec"

		SetNodeStatusMetrics(name, v1alpha1.StatusComplete, 3)
		Expect(seriesFor(gatherFamily(legacyMetricPrefix+"node_status_count"), labelSkyhookName, name)).NotTo(BeNil())
		Expect(seriesFor(gatherFamily(metricPrefix+"node_status_count"), labelNodeWrightName, name)).NotTo(BeNil())

		nodewright_node_status_count.Delete(name, string(v1alpha1.StatusComplete))

		Expect(seriesFor(gatherFamily(legacyMetricPrefix+"node_status_count"), labelSkyhookName, name)).To(BeNil())
		Expect(seriesFor(gatherFamily(metricPrefix+"node_status_count"), labelNodeWrightName, name)).To(BeNil())
	})

	// DisableLegacyMetrics is deliberately one-way in production, so this spec restores
	// the package default itself rather than leaving the rest of the suite with the
	// legacy half switched off.
	It("stops exporting the legacy series when disabled, and keeps the current ones", func() {
		const name = "dual-disable-spec"

		DeferCleanup(func() {
			legacyMetricsEnabled.Store(true)
			for _, m := range allMetrics {
				metrics.Registry.MustRegister(m.legacy)
			}
		})

		DisableLegacyMetrics()

		SetNodeTargetCountMetrics(name, 5)

		Expect(gatherFamily(legacyMetricPrefix+"node_target_count")).To(BeNil(),
			"unregistered legacy collectors must not appear in the exposition at all")

		current := seriesFor(gatherFamily(metricPrefix+"node_target_count"), labelNodeWrightName, name)
		Expect(current).NotTo(BeNil())
		Expect(current.GetGauge().GetValue()).To(Equal(5.0))
	})

	It("points the legacy help text at its replacement and names the removal release", func() {
		const name = "dual-help-spec"
		SetSkyhookStatusMetrics(name, v1alpha1.StatusComplete, true)

		legacy := gatherFamily(legacyMetricPrefix + "status")
		Expect(legacy).NotTo(BeNil())
		Expect(legacy.GetHelp()).To(ContainSubstring(metricPrefix + "status"))
		Expect(legacy.GetHelp()).To(ContainSubstring(labelNodeWrightName))
		Expect(legacy.GetHelp()).To(ContainSubstring(legacyMetricRemovalRelease))

		current := gatherFamily(metricPrefix + "status")
		Expect(current).NotTo(BeNil())
		Expect(current.GetHelp()).NotTo(ContainSubstring("DEPRECATED"))
	})
})

var _ = Describe("metric series that leave the spec", func() {

	packageFamilies := []string{"package_state_count", "package_stage_count", "package_restarts_count"}
	rolloutFamilies := []string{
		"rollout_matched_nodes", "rollout_ceiling", "rollout_in_progress", "rollout_completed",
		"rollout_progress_percent", "rollout_current_batch", "rollout_consecutive_failures", "rollout_should_stop",
	}

	// expectNoSeries checks both halves of each family for a series that carries
	// every label in want, keyed by the half's own CR-name label.
	expectNoSeries := func(families []string, name string, want map[string]string) {
		for _, family := range families {
			for prefix, nameLabel := range map[string]string{
				metricPrefix:       labelNodeWrightName,
				legacyMetricPrefix: labelSkyhookName,
			} {
				labels := map[string]string{nameLabel: name}
				for k, v := range want {
					labels[k] = v
				}
				ExpectWithOffset(1, seriesMatching(prefix+family, labels)).To(BeEmpty(),
					"%s%s still reports %v", prefix, family, labels)
			}
		}
	}

	It("drops a package version's series when the spec moves to a new version", func() {
		const name = "stale-version-spec"
		erroring := packageOnNode{v1alpha1.StateErroring, v1alpha1.StageApply}
		complete := packageOnNode{v1alpha1.StateComplete, v1alpha1.StageConfig}

		reportPass(name, v1alpha1.PackageRef{Name: "foo", Version: "1.0.0"},
			[]packageOnNode{erroring, erroring, erroring})
		Expect(gaugeValue(metricPrefix+"package_state_count", map[string]string{
			labelNodeWrightName: name, labelPackageVersion: "1.0.0", "state": string(v1alpha1.StateErroring),
		})).To(Equal(3.0))

		reportPass(name, v1alpha1.PackageRef{Name: "foo", Version: "1.0.1"},
			[]packageOnNode{complete, complete, complete})

		expectNoSeries(packageFamilies, name, map[string]string{labelPackageVersion: "1.0.0"})
		Expect(gaugeValue(metricPrefix+"package_state_count", map[string]string{
			labelNodeWrightName: name, labelPackageVersion: "1.0.1", "state": string(v1alpha1.StateComplete),
		})).To(Equal(3.0))
	})

	It("drops a compartment's rollout series when it leaves the deployment policy", func() {
		const name = "stale-compartment-spec"
		pkg := v1alpha1.PackageRef{Name: "foo", Version: "1.0.0"}

		reportPass(name, pkg, nil, "kept", "removed")
		Expect(seriesMatching(metricPrefix+"rollout_matched_nodes", map[string]string{
			labelNodeWrightName: name, labelCompartmentName: "removed",
		})).To(HaveLen(1))

		reportPass(name, pkg, nil, "kept")

		expectNoSeries(rolloutFamilies, name, map[string]string{labelCompartmentName: "removed"})
		Expect(seriesMatching(metricPrefix+"rollout_matched_nodes", map[string]string{
			labelNodeWrightName: name, labelCompartmentName: "kept",
		})).To(HaveLen(1))
	})

	It("drops a compartment's rollout series under a policy or strategy it no longer uses", func() {
		const name = "stale-strategy-spec"
		unknown, linear := string(v1alpha1.StrategyTypeUnknown), string(v1alpha1.StrategyTypeLinear)
		SetRolloutMetrics(name, LegacyPolicyName, "kept", linear, v1alpha1.CompartmentStatus{Matched: 2})
		SetRolloutMetrics(name, "old-policy", "kept", unknown, v1alpha1.CompartmentStatus{Matched: 2})

		reportPass(name, v1alpha1.PackageRef{Name: "foo", Version: "1.0.0"}, nil, "kept")

		expectNoSeries(rolloutFamilies, name, map[string]string{labelStrategy: linear})
		expectNoSeries(rolloutFamilies, name, map[string]string{labelPolicyName: "old-policy"})
		Expect(seriesMatching(metricPrefix+"rollout_matched_nodes", map[string]string{
			labelNodeWrightName: name, labelPolicyName: LegacyPolicyName, labelCompartmentName: "kept", labelStrategy: unknown,
		})).To(HaveLen(1))
	})

	It("keeps another NodeWright's series of the same package", func() {
		const name, other = "stale-scope-spec", "stale-scope-other-spec"
		complete := packageOnNode{v1alpha1.StateComplete, v1alpha1.StageConfig}

		reportPass(other, v1alpha1.PackageRef{Name: "foo", Version: "1.0.0"}, []packageOnNode{complete})
		reportPass(name, v1alpha1.PackageRef{Name: "foo", Version: "2.0.0"}, []packageOnNode{complete})

		Expect(gaugeValue(metricPrefix+"package_state_count", map[string]string{
			labelNodeWrightName: other, labelPackageVersion: "1.0.0", "state": string(v1alpha1.StateComplete),
		})).To(Equal(1.0))
	})

	It("removes every series of a deleted NodeWright, including earlier versions and compartments", func() {
		const name, other = "deleted-nodewright-spec", "deleted-nodewright-other-spec"
		pkg := v1alpha1.PackageRef{Name: "foo", Version: "2.0.0"}

		// Series a pass would no longer touch: an earlier version and a compartment
		// of a policy the NodeWright has since left.
		SetPackageStateMetrics(name, "foo", "1.0.0", v1alpha1.StateErroring, 2)
		SetPackageStageMetrics(name, "foo", "1.0.0", v1alpha1.StageApply, 2)
		SetPackageRestartsMetrics(name, "foo", "1.0.0", 4)
		SetRolloutMetrics(name, "old-policy", "gone", "linear", v1alpha1.CompartmentStatus{Matched: 2})
		SetPackageStateMetrics(other, "foo", "1.0.0", v1alpha1.StateComplete, 1)

		nw := &v1alpha1.NodeWright{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1alpha1.NodeWrightSpec{
				Packages: map[string]v1alpha1.Package{pkg.Name: {PackageRef: pkg, Image: "image"}},
			},
		}
		zeroOutSkyhookMetrics(&skyhookNodes{
			skyhook:      wrapper.NewSkyhookWrapper(nw),
			compartments: make(map[string]*wrapper.Compartment),
		})

		for _, m := range allMetrics {
			expectNoSeries([]string{m.name}, name, nil)
		}
		Expect(seriesMatching(metricPrefix+"package_state_count", map[string]string{
			labelNodeWrightName: other,
		})).To(HaveLen(1))
	})

	It("counts every node in a state or stage, whichever stage or state it pairs with", func() {
		const name = "state-stage-sum-spec"
		reportPass(name, v1alpha1.PackageRef{Name: "foo", Version: "1.0.0"}, []packageOnNode{
			{v1alpha1.StateErroring, v1alpha1.StageApply},
			{v1alpha1.StateErroring, v1alpha1.StageApply},
			{v1alpha1.StateErroring, v1alpha1.StageConfig},
			{v1alpha1.StateInProgress, v1alpha1.StageApply},
		})

		series := func(label, value string) map[string]string {
			return map[string]string{labelNodeWrightName: name, labelPackageVersion: "1.0.0", label: value}
		}
		Expect(gaugeValue(metricPrefix+"package_state_count", series("state", string(v1alpha1.StateErroring)))).To(Equal(3.0))
		Expect(gaugeValue(metricPrefix+"package_state_count", series("state", string(v1alpha1.StateInProgress)))).To(Equal(1.0))
		Expect(gaugeValue(metricPrefix+"package_stage_count", series("stage", string(v1alpha1.StageApply)))).To(Equal(3.0))
		Expect(gaugeValue(metricPrefix+"package_stage_count", series("stage", string(v1alpha1.StageConfig)))).To(Equal(1.0))
	})
})
