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

package resources

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	shophubv1alpha1 "github.com/nikola031ue/shop-operator/api/v1alpha1"
)

const tTemplate = `{"uid":"__SHOP__","title":"Shop __NAME__","panels":[{"expr":"up{shop=\"__SHOP__\"}"}]}`

func light() *shophubv1alpha1.Shop {
	return shop(shophubv1alpha1.AvailabilityStandard, shophubv1alpha1.DatabaseLight)
}

func TestDashboard(t *testing.T) {
	labels := map[string]string{"app.kubernetes.io/managed-by": "shop-operator", "shophub.io/shop": tShop}
	cm, err := Dashboard(light(), labels, tTemplate)
	if err != nil {
		t.Fatal(err)
	}
	if cm.Name != "acme-dashboard" || cm.Namespace != light().Namespace || cm.Kind != "ConfigMap" {
		t.Fatalf("meta = %+v", cm.ObjectMeta)
	}
	if cm.Labels[LabelDashboard] != "1" || cm.Labels["shophub.io/shop"] != tShop || cm.Labels["app.kubernetes.io/managed-by"] != "shop-operator" {
		t.Fatalf("labels = %v", cm.Labels)
	}
	if len(labels) != 2 {
		t.Fatalf("the caller's labels were changed: %v", labels)
	}
	var d struct {
		UID    string `json:"uid"`
		Panels []struct{ Expr string }
	}
	if err := json.Unmarshal([]byte(cm.Data["acme.json"]), &d); err != nil || len(cm.Data) != 1 {
		t.Fatalf("data = %v, %v", cm.Data, err)
	}
	if d.UID != tShop || d.Panels[0].Expr != `up{shop="acme"}` {
		t.Fatalf("dashboard = %+v", d)
	}
}

// Any display name stays a plain title: it can't break the JSON, add a field or pull in the id.
func TestDashboardEscapesTheDisplayName(t *testing.T) {
	for _, name := range []string{
		`Šop "kod" \ Mike`, "two\nlines\tand tab", `"},"uid":"other","x":{"y":"`, "__SHOP__ and __NAME__", `<b>&"</b>`, "", "ћирилица 🛒", `"quoted"`,
	} {
		s := light()
		s.Spec.ShopName = name
		cm, err := Dashboard(s, nil, tTemplate)
		if err != nil {
			t.Fatalf("%q: %v", name, err)
		}
		var d map[string]any
		if err := json.Unmarshal([]byte(cm.Data["acme.json"]), &d); err != nil {
			t.Fatalf("%q: %v", name, err)
		}
		if d["title"] != "Shop "+name || d["uid"] != tShop || len(d) != 3 {
			t.Fatalf("%q gave %v", name, d)
		}
	}
}

func TestDashboardRefusesABadTemplate(t *testing.T) {
	for _, tpl := range []string{"", "not json", `{"uid":"fixed","title":"__NAME__"}`, `{"title":"__NAME__"}`, `[]`} {
		if cm, err := Dashboard(light(), nil, tpl); !errors.Is(err, ErrDashboardTemplate) || cm != nil {
			t.Errorf("template %q: %v, %v", tpl, cm, err)
		}
	}
}

func TestAlerts(t *testing.T) {
	u := Alerts(light(), map[string]string{"shophub.io/owner": tOwner}, "ch-discord-webhook")
	if u.GetAPIVersion() != "monitoring.coreos.com/v1alpha1" || u.GetKind() != "AlertmanagerConfig" ||
		u.GetName() != "acme-alerts" || u.GetNamespace() != light().Namespace || u.GetLabels()["shophub.io/owner"] != tOwner {
		t.Fatalf("meta = %v", u.Object["metadata"])
	}
	matchers, _, _ := unstructured.NestedSlice(u.Object, "spec", "route", "matchers")
	if len(matchers) != 1 {
		t.Fatalf("matchers = %v", matchers)
	}
	if m := matchers[0].(map[string]any); m["name"] != "shop" || m["value"] != tShop || m["matchType"] != "=" {
		t.Fatalf("matcher = %v", m)
	}
	receivers, _, _ := unstructured.NestedSlice(u.Object, "spec", "receivers")
	r := receivers[0].(map[string]any)
	dc := r["discordConfigs"].([]any)
	route, _, _ := unstructured.NestedString(u.Object, "spec", "route", "receiver")
	if len(receivers) != 1 || len(dc) != 1 || r["name"] != route {
		t.Fatalf("receivers = %v, route %q", receivers, route)
	}
	c := dc[0].(map[string]any)
	if url := c["apiURL"].(map[string]any); url["name"] != "ch-discord-webhook" || url["key"] != "url" || c["sendResolved"] != true {
		t.Fatalf("discord = %v", c)
	}
	// contracts/monitoring.md "Routes".
	for k, want := range map[string]string{"groupWait": "30s", "groupInterval": "1m", "repeatInterval": "4h"} {
		if got, _, _ := unstructured.NestedString(u.Object, "spec", "route", k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if by, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "route", "groupBy"); strings.Join(by, ",") != "alertname,shop" {
		t.Errorf("groupBy = %v", by)
	}
	if !strings.Contains(alertMessage, `{{ "\n" }}`) {
		t.Errorf("message = %q", alertMessage)
	}
}

// contracts/operator.md "Shop pods": the metrics port and, only with an endpoint, the tracing settings.
func TestDeploymentMonitoringWiring(t *testing.T) {
	p := params(light())
	c := Deployment(p).Spec.Template.Spec.Containers[0]
	env := envMap(c)
	if env["METRICS_PORT"].Value != "8082" {
		t.Fatalf("METRICS_PORT = %+v", env["METRICS_PORT"])
	}
	port := c.Ports[len(c.Ports)-1]
	if port.Name != "metrics" || port.ContainerPort != 8082 {
		t.Fatalf("ports = %+v", c.Ports)
	}
	for _, name := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_SERVICE_NAME", "OTEL_RESOURCE_ATTRIBUTES"} {
		if _, set := env[name]; set {
			t.Errorf("%s must be absent without an endpoint", name)
		}
	}
	for _, sp := range Service(p).Spec.Ports {
		if sp.Port == 8082 {
			t.Errorf("the Service must not expose the metrics port: %+v", sp)
		}
	}

	p.OTLPEndpoint = "http://tempo.monitoring:4318"
	env = envMap(Deployment(p).Spec.Template.Spec.Containers[0])
	for name, want := range map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": p.OTLPEndpoint, "OTEL_SERVICE_NAME": "shop", "OTEL_RESOURCE_ATTRIBUTES": "shop=acme",
	} {
		if env[name].Value != want {
			t.Errorf("%s = %q, want %q", name, env[name].Value, want)
		}
	}
}

func TestNetworkPolicyAdmitsPrometheusOnTheMetricsPortOnly(t *testing.T) {
	p := routedParams()
	p.MonitoringNamespace = "monitoring"
	rules := NetworkPolicy(p).Spec.Ingress
	if len(rules) != 3 {
		t.Fatalf("rules = %+v", rules)
	}
	for i, r := range rules {
		for _, port := range r.Ports {
			if (port.Port.IntValue() == 8082) != (i == 2) {
				t.Fatalf("rule %d has port %v", i, port.Port)
			}
		}
	}
	m := rules[2]
	if len(m.From) != 1 || len(m.Ports) != 1 {
		t.Fatalf("rule = %+v", m)
	}
	f := m.From[0]
	if f.NamespaceSelector.MatchLabels[LabelNamespaceName] != "monitoring" || len(f.NamespaceSelector.MatchLabels) != 1 ||
		f.PodSelector == nil || f.PodSelector.MatchLabels["app.kubernetes.io/name"] != "prometheus" {
		t.Fatalf("peer = %+v", f)
	}

	p.MonitoringNamespace = ""
	if got := NetworkPolicy(p).Spec.Ingress; len(got) != 2 {
		t.Fatalf("without a monitoring namespace nothing may reach the metrics port: %+v", []networkingv1.NetworkPolicyIngressRule(got))
	}
}
