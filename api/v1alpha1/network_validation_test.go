/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	"context"
	"encoding/json"
	"testing"

	. "github.com/onsi/gomega"
	aiv1beta1 "github.com/openshift/assisted-service/api/v1beta1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func networkValidationFixture() *ClusterInstance {
	return &ClusterInstance{Spec: ClusterInstanceSpec{
		ClusterType:  ClusterTypeSNO,
		TemplateRefs: []TemplateRef{{Name: "cluster", Namespace: "templates"}},
		Nodes: []NodeSpec{{HostName: "node1", Role: "master",
			BmcAddress: "redfish://example.com", BootMACAddress: "00:11:22:33:44:55",
			TemplateRefs: []TemplateRef{{Name: "node", Namespace: "templates"}},
			NodeNetwork: &aiv1beta1.NMStateConfigSpec{
				Interfaces: []*aiv1beta1.Interface{
					{Name: "eno1", MacAddress: "00:11:22:33:44:55"},
					{Name: "eno2", MacAddress: "00:11:22:33:44:77"},
				},
			},
			TemplateData: map[string]apiextensionsv1.JSON{
				"ip":          {Raw: []byte(`"192.0.2.10"`)},
				"extraLabels": {Raw: []byte(`{"foo":"old"}`)},
			},
		}},
	}}
}

func TestNetworkParameterAdmission(t *testing.T) {
	g := NewWithT(t)
	v := &clusterInstanceValidator{}
	_, err := v.ValidateCreate(context.Background(), networkValidationFixture())
	g.Expect(err).To(Succeed())
	withoutNetwork := networkValidationFixture()
	withoutNetwork.Spec.Nodes[0].NodeNetwork = nil
	_, err = v.ValidateCreate(context.Background(), withoutNetwork)
	g.Expect(err).To(Succeed())

	for _, state := range []struct {
		name                                                               string
		hold, release, provisioning, completed, reinstall, active, allowed bool
	}{
		{name: "held", hold: true, allowed: true},
		{name: "release hold with final edits", hold: true, release: true, allowed: true},
		{name: "unknown status"},
		{name: "active provisioning", provisioning: true},
		{name: "completed", completed: true},
		{name: "completed even if hold remains set", hold: true, completed: true},
		{name: "new reinstall", completed: true, reinstall: true},
		{name: "active reinstall", completed: true, reinstall: true, active: true},
	} {
		t.Run(state.name, func(t *testing.T) {
			g := NewWithT(t)
			old := withoutNetwork.DeepCopy()
			old.Spec.HoldInstallation = state.hold
			if state.provisioning {
				old.Status.Conditions = []metav1.Condition{{Type: string(ClusterProvisioned),
					Status: metav1.ConditionFalse, Reason: string(InProgress)}}
			}
			if state.completed {
				old.Status.Conditions = []metav1.Condition{{Type: string(ClusterProvisioned),
					Status: metav1.ConditionTrue, Reason: string(Completed)}}
			}
			if state.active {
				old.Spec.Reinstall = &ReinstallSpec{Generation: "reinstall-1"}
				old.Status.Reinstall = &ReinstallStatus{InProgressGeneration: "reinstall-1"}
			}
			updated := old.DeepCopy()
			if state.release {
				updated.Spec.HoldInstallation = false
			}
			if state.reinstall {
				updated.Spec.Reinstall = &ReinstallSpec{Generation: "reinstall-1"}
			}
			updated.Spec.Nodes[0].TemplateData["ip"] = apiextensionsv1.JSON{Raw: []byte(`"192.0.2.20"`)}
			_, err := v.ValidateUpdate(context.Background(), old, updated)
			if state.allowed {
				g.Expect(err).To(Succeed())
			} else {
				g.Expect(err).To(HaveOccurred())
			}
		})
	}
}

func TestPostProvisioningNodeLabelPermissions(t *testing.T) {
	g := NewWithT(t)
	v := &clusterInstanceValidator{}
	old := networkValidationFixture()
	old.Status.Conditions = []metav1.Condition{{Type: string(ClusterProvisioned),
		Status: metav1.ConditionTrue, Reason: string(Completed)}}
	old.Spec.Nodes[0].NodeLabels = map[string]string{"extraLabels": "old"}
	old.Spec.Nodes[0].ExtraLabels = map[string]map[string]string{"ConfigMap": {"example": "old"}}
	updated := old.DeepCopy()
	updated.Spec.Nodes[0].ExtraLabels["ConfigMap"]["example"] = "new"
	_, err := v.ValidateUpdate(context.Background(), old, updated)
	g.Expect(err).To(Succeed())
	updated.Spec.Nodes[0].NodeLabels["extraLabels"] = "new"
	_, err = v.ValidateUpdate(context.Background(), old, updated)
	g.Expect(err).To(MatchError(ContainSubstring("/nodeLabels/extraLabels")))
}

func TestReinstallInterfaceCompatibility(t *testing.T) {
	v := &clusterInstanceValidator{}
	for _, parameters := range []struct {
		name    string
		present bool
	}{{"parameters absent", false}, {"parameters present", true}} {
		for _, change := range []struct {
			name   string
			mutate func(*NodeSpec)
		}{
			{"rename", func(node *NodeSpec) { node.NodeNetwork.Interfaces[0].Name = "eno3" }},
			{"add", func(node *NodeSpec) {
				node.NodeNetwork.Interfaces = append(node.NodeNetwork.Interfaces,
					&aiv1beta1.Interface{Name: "eno3", MacAddress: "00:11:22:33:44:88"})
			}},
			{"remove", func(node *NodeSpec) { node.NodeNetwork.Interfaces = node.NodeNetwork.Interfaces[:1] }},
			{"MAC", func(node *NodeSpec) { node.NodeNetwork.Interfaces[0].MacAddress = "00:11:22:33:44:66" }},
		} {
			t.Run(parameters.name+"/"+change.name, func(t *testing.T) {
				g := NewWithT(t)
				old := networkValidationFixture()
				old.Status.Conditions = []metav1.Condition{{Type: string(ClusterProvisioned),
					Status: metav1.ConditionTrue, Reason: string(Completed)}}
				if !parameters.present {
					old.Spec.Nodes[0].TemplateData = nil
				}
				updated := old.DeepCopy()
				updated.Spec.Reinstall = &ReinstallSpec{Generation: "reinstall-1"}
				change.mutate(&updated.Spec.Nodes[0])
				_, err := v.ValidateUpdate(context.Background(), old, updated)
				g.Expect(err).To(Succeed(), "existing interface update permissions must be preserved")

				if updated.Spec.Nodes[0].TemplateData == nil {
					updated.Spec.Nodes[0].TemplateData = map[string]apiextensionsv1.JSON{}
				}
				updated.Spec.Nodes[0].TemplateData["extraLabels"] = apiextensionsv1.JSON{Raw: []byte(`{"foo":"new"}`)}
				_, err = v.ValidateUpdate(context.Background(), old, updated)
				g.Expect(err).To(MatchError(ContainSubstring("templateData")), "a permitted interface edit must not allow parameter changes")
			})
		}
	}
}

func TestParameterAdmissionWithoutNetwork(t *testing.T) {
	v := &clusterInstanceValidator{}
	for _, change := range []struct {
		name, before, after string
		unchanged           bool
	}{
		{"add map", `null`, `{"extraLabels":null}`, false},
		{"remove map", `{"extraLabels":null}`, `null`, false},
		{"delete null key", `{"extraLabels":null}`, `{}`, false},
		{"edit boolean", `{"extraLabels":false}`, `{"extraLabels":true}`, false},
		{"escaped key", `{"extraLabels/a~b":true}`, `{"extraLabels/a~b":false}`, false},
		{"nested large integer", `{"extraLabels":{"ids":[9007199254740992]}}`,
			`{"extraLabels":{"ids":[9007199254740993]}}`, false},
		{"array order", `{"extraLabels":[1,2]}`, `{"extraLabels":[2,1]}`, false},
		{"object order and whitespace", `{"extraLabels":{"a":9007199254740993,"b":null}}`,
			`{"extraLabels": {"b": null, "a": 9007199254740993}}`, true},
		{"omitted empty map", `null`, `{}`, true},
	} {
		t.Run(change.name, func(t *testing.T) {
			g := NewWithT(t)
			old := networkValidationFixture()
			old.Spec.Nodes[0].NodeNetwork = nil
			old.Spec.Nodes[0].TemplateData = nil
			g.Expect(json.Unmarshal([]byte(change.before), &old.Spec.Nodes[0].TemplateData)).To(Succeed())
			old.Status.Conditions = []metav1.Condition{{Type: string(ClusterProvisioned),
				Status: metav1.ConditionTrue, Reason: string(Completed)}}
			updated := old.DeepCopy()
			updated.Spec.Nodes[0].TemplateData = nil
			g.Expect(json.Unmarshal([]byte(change.after), &updated.Spec.Nodes[0].TemplateData)).To(Succeed())
			// Legitimate label changes must still be accepted with equivalent parameters.
			updated.Spec.Nodes[0].ExtraLabels = map[string]map[string]string{"ConfigMap": {"example": "value"}}
			_, err := v.ValidateUpdate(context.Background(), old, updated)
			if change.unchanged {
				g.Expect(err).To(Succeed())
			} else {
				g.Expect(err).To(MatchError(ContainSubstring("templateData")))
			}
		})
	}
}

func TestNetworkParametersOnReplacementNode(t *testing.T) {
	g := NewWithT(t)
	v := &clusterInstanceValidator{}
	old := networkValidationFixture()
	old.Status.Conditions = []metav1.Condition{{Type: string(ClusterProvisioned),
		Status: metav1.ConditionTrue, Reason: string(Completed)}}
	updated := old.DeepCopy()
	updated.Spec.Nodes[0].HostName = "replacement"
	updated.Spec.Nodes[0].TemplateData["ip"] = apiextensionsv1.JSON{Raw: []byte(`"192.0.2.20"`)}
	_, err := v.ValidateUpdate(context.Background(), old, updated)
	g.Expect(err).To(Succeed(), "a replacement can supply parameters after provisioning")

	old.Status.Conditions[0].Status = metav1.ConditionFalse
	old.Status.Conditions[0].Reason = string(InProgress)
	updated.Status = old.Status
	_, err = v.ValidateUpdate(context.Background(), old, updated)
	g.Expect(err).To(MatchError(ContainSubstring("spec update not allowed during provisioning")))
}

func TestNetworkParametersDuringScaleOut(t *testing.T) {
	g := NewWithT(t)
	old := networkValidationFixture()
	old.Status.Conditions = []metav1.Condition{{Type: string(ClusterProvisioned),
		Status: metav1.ConditionTrue, Reason: string(Completed)}}
	updated := old.DeepCopy()
	worker := updated.Spec.Nodes[0].DeepCopy()
	worker.HostName, worker.Role = "worker1", "worker"
	worker.TemplateData["ip"] = apiextensionsv1.JSON{Raw: []byte(`"192.0.2.20"`)}
	updated.Spec.Nodes = append([]NodeSpec{*worker}, updated.Spec.Nodes...)
	v := &clusterInstanceValidator{}
	_, err := v.ValidateUpdate(context.Background(), old, updated)
	g.Expect(err).To(Succeed())
	for _, key := range []string{"ip", "extraLabels", "bmcAddress", "rootDeviceHints", "nodeNetwork/interfaces"} {
		changed := updated.DeepCopy()
		changed.Spec.Nodes[1].TemplateData[key] = apiextensionsv1.JSON{Raw: []byte(`"192.0.2.30"`)}
		_, err = v.ValidateUpdate(context.Background(), old, changed)
		g.Expect(err).To(HaveOccurred(), "scale-out must not bypass immutability for key %q", key)
	}
}
