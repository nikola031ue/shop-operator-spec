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
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	shophubv1alpha1 "github.com/nikola031ue/shop-operator/api/v1alpha1"
)

// Per-Shop monitoring children (spec 006 data-model.md "Per-shop objects").
func DashboardName(shop *shophubv1alpha1.Shop) string { return shop.Name + "-dashboard" }
func AlertsName(shop *shophubv1alpha1.Shop) string    { return shop.Name + "-alerts" }

const (
	// LabelDashboard is what Grafana's sidecar selects dashboard ConfigMaps by.
	LabelDashboard = "grafana_dashboard"
	// MetricsPort is the shop app's metrics port (shop 0.4.0); only Prometheus may reach it.
	MetricsPort = 8082
	// WebhookURLKey is the key of a channel's webhook Secret that holds the URL.
	WebhookURLKey = "url"
)

// Placeholders of the dashboard template: the Shop's name (id) and its display name.
const (
	placeholderShop = "__SHOP__"
	placeholderName = "__NAME__"
)

// ErrDashboardTemplate is returned when the rendered dashboard isn't valid.
var ErrDashboardTemplate = errors.New("the dashboard template does not give a valid dashboard")

// Dashboard builds a Shop's own Grafana dashboard from the chart's template. The display name is
// JSON-escaped, and both placeholders are replaced in one pass, so a name can't inject anything.
// The UID is always the Shop's name, so every Shop has its own address.
func Dashboard(shop *shophubv1alpha1.Shop, labels map[string]string, template string) (*corev1.ConfigMap, error) {
	quoted, err := json.Marshal(shop.Spec.ShopName)
	if err != nil {
		return nil, err
	}
	rendered := strings.NewReplacer(
		placeholderShop, shop.Name,
		placeholderName, strings.TrimSuffix(strings.TrimPrefix(string(quoted), `"`), `"`),
	).Replace(template)
	var d map[string]any
	if err := json.Unmarshal([]byte(rendered), &d); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDashboardTemplate, err)
	}
	if d["uid"] != shop.Name {
		return nil, fmt.Errorf("%w: its uid must be %s", ErrDashboardTemplate, placeholderShop)
	}
	return &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{
			Name: DashboardName(shop), Namespace: shop.Namespace, Labels: merge(labels, map[string]string{LabelDashboard: "1"}),
		},
		Data: map[string]string{shop.Name + ".json": rendered},
	}, nil
}

// Alerts builds the AlertmanagerConfig that sends alerts about this Shop, and no other, to its own
// Discord channel (spec 006 FR-018). The webhook URL stays in webhookSecret. The platform's route
// gets the same alerts (chart shophub-discord).
func Alerts(shop *shophubv1alpha1.Shop, labels map[string]string, webhookSecret string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		keySpec: map[string]any{
			"receivers": []any{map[string]any{
				keyName: alertReceiver,
				"discordConfigs": []any{map[string]any{
					"apiURL":       map[string]any{keyName: webhookSecret, "key": WebhookURLKey},
					"sendResolved": true,
					"title":        alertTitle,
					"message":      alertMessage,
				}},
			}},
			"route": map[string]any{
				"receiver":       alertReceiver,
				"matchers":       []any{map[string]any{keyName: nameShop, "value": shop.Name, "matchType": "="}},
				"groupBy":        []any{"alertname", nameShop},
				"groupWait":      "30s",
				"groupInterval":  "1m",
				"repeatInterval": "4h",
			},
		},
	}}
	u.SetAPIVersion("monitoring.coreos.com/v1alpha1")
	u.SetKind("AlertmanagerConfig")
	u.SetName(AlertsName(shop))
	u.SetNamespace(shop.Namespace)
	u.SetLabels(merge(labels))
	return u
}

// The same texts as the platform's route in chart shophub-discord.
const (
	alertReceiver = "discord"
	alertTitle    = `{{ if eq .Status "firing" }}FIRING{{ else }}RESOLVED{{ end }}: {{ .CommonLabels.alertname }}{{ with .CommonLabels.shop }} ({{ . }}){{ end }}`
	alertMessage  = `{{ range .Alerts }}{{ .Annotations.summary }}{{ "\n" }}{{ end }}`
)
