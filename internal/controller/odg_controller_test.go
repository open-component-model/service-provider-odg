package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1alpha1 "github.com/open-component-model/service-provider-odg/api/v1alpha1"
)

func jsonOf(t *testing.T, v any) *apiextensionsv1.JSON {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("jsonOf: %v", err)
	}
	return &apiextensionsv1.JSON{Raw: raw}
}

func unmarshal(t *testing.T, j *apiextensionsv1.JSON) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(j.Raw, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return m
}

func TestIsExtensionEnabled(t *testing.T) {
	tests := []struct {
		name   string
		extCfg map[string]any
		key    string
		want   bool
	}{
		{
			name:   "nil extCfg returns false",
			extCfg: nil,
			key:    "blackduck",
			want:   false,
		},
		{
			name:   "absent key returns false",
			extCfg: map[string]any{"other": map[string]any{"enabled": true}},
			key:    "blackduck",
			want:   false,
		},
		{
			name:   "entry with enabled=true returns true",
			extCfg: map[string]any{"blackduck": map[string]any{"enabled": true}},
			key:    "blackduck",
			want:   true,
		},
		{
			name:   "entry with enabled=false returns false",
			extCfg: map[string]any{"blackduck": map[string]any{"enabled": false}},
			key:    "blackduck",
			want:   false,
		},
		{
			name:   "entry without enabled field returns true",
			extCfg: map[string]any{"blackduck": map[string]any{"some_config": "value"}},
			key:    "blackduck",
			want:   true,
		},
		{
			name:   "entry with empty map returns true",
			extCfg: map[string]any{"blackduck": map[string]any{}},
			key:    "blackduck",
			want:   true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isExtensionEnabled(tc.extCfg, tc.key); got != tc.want {
				t.Errorf("isExtensionEnabled(%v, %q) = %v, want %v", tc.extCfg, tc.key, got, tc.want)
			}
		})
	}
}

func TestSyncExtensionsFromBootstrapping(t *testing.T) {
	r := &ODGReconciler{} // no cluster clients needed: ODG has no ConfigurationRef/SecretsRef
	svcobj := &apiv1alpha1.ODG{}

	chartURL := "oci://example.com/chart"
	makeChart := func(name string, values any) apiv1alpha1.ODGChart {
		ch := apiv1alpha1.ODGChart{ChartName: name, ChartURL: &chartURL}
		if values != nil {
			ch.HelmValues = jsonOf(t, values)
		}
		return ch
	}

	tests := []struct {
		name           string
		charts         []apiv1alpha1.ODGChart
		wantCharts     []string       // chart names expected to survive filtering
		wantExtensions map[string]any // expected top-level keys in extensions helmValues
	}{
		{
			name: "gated charts absent from extCfg are removed",
			charts: []apiv1alpha1.ODGChart{
				makeChart("bootstrapping", map[string]any{
					"extensions_cfg": map[string]any{},
				}),
				makeChart("blackduck", nil),
				makeChart("sla-report", nil),
				makeChart("findings-report", nil),
				makeChart("extensions", nil),
			},
			wantCharts:     []string{"bootstrapping", "extensions"},
			wantExtensions: nil,
		},
		{
			name: "gated charts with enabled=true are kept",
			charts: []apiv1alpha1.ODGChart{
				makeChart("bootstrapping", map[string]any{
					"extensions_cfg": map[string]any{
						"blackduck":              map[string]any{"enabled": true},
						"sla_violation_profiler": map[string]any{"enabled": true},
						"findings_report":        map[string]any{"enabled": true},
					},
				}),
				makeChart("blackduck", nil),
				makeChart("sla-report", nil),
				makeChart("findings-report", nil),
				makeChart("extensions", nil),
			},
			wantCharts: []string{"bootstrapping", "blackduck", "sla-report", "findings-report", "extensions"},
			wantExtensions: map[string]any{
				"blackduck":              map[string]any{"enabled": true},
				"sla-violation-profiler": map[string]any{"enabled": true},
				"findings-report":        map[string]any{"enabled": true},
			},
		},
		{
			name: "gated chart with enabled=false is removed",
			charts: []apiv1alpha1.ODGChart{
				makeChart("bootstrapping", map[string]any{
					"extensions_cfg": map[string]any{
						"blackduck": map[string]any{"enabled": false},
					},
				}),
				makeChart("blackduck", nil),
				makeChart("extensions", nil),
			},
			wantCharts:     []string{"bootstrapping", "extensions"},
			wantExtensions: map[string]any{"blackduck": map[string]any{"enabled": false}},
		},
		{
			name: "entry without enabled field keeps chart and sets enabled=true in extensions",
			charts: []apiv1alpha1.ODGChart{
				makeChart("bootstrapping", map[string]any{
					"extensions_cfg": map[string]any{
						"blackduck": map[string]any{"some_cfg": "val"},
					},
				}),
				makeChart("blackduck", nil),
				makeChart("extensions", nil),
			},
			wantCharts:     []string{"bootstrapping", "blackduck", "extensions"},
			wantExtensions: map[string]any{"blackduck": map[string]any{"enabled": true}},
		},
		{
			name: "extensions overlay merges on top of existing extensions values",
			charts: []apiv1alpha1.ODGChart{
				makeChart("bootstrapping", map[string]any{
					"extensions_cfg": map[string]any{
						"cache_manager": map[string]any{"enabled": true},
					},
				}),
				makeChart("extensions", map[string]any{
					"global":        map[string]any{"image": map[string]any{"tag": "1.0"}},
					"cache-manager": map[string]any{"enabled": false},
				}),
			},
			wantCharts: []string{"bootstrapping", "extensions"},
			wantExtensions: map[string]any{
				"global":        map[string]any{"image": map[string]any{"tag": "1.0"}},
				"cache-manager": map[string]any{"enabled": true},
			},
		},
		{
			name: "no bootstrapping chart is a no-op",
			charts: []apiv1alpha1.ODGChart{
				makeChart("extensions", nil),
				makeChart("blackduck", nil),
			},
			wantCharts:     []string{"extensions", "blackduck"},
			wantExtensions: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pc := &apiv1alpha1.ProviderConfig{}
			pc.Spec.Charts = make([]apiv1alpha1.ODGChart, len(tc.charts))
			copy(pc.Spec.Charts, tc.charts)

			if err := r.syncExtensionsFromBootstrapping(context.Background(), svcobj, pc); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			gotNames := make([]string, len(pc.Spec.Charts))
			for i, ch := range pc.Spec.Charts {
				gotNames[i] = ch.ChartName
			}
			wantSet := make(map[string]bool, len(tc.wantCharts))
			for _, n := range tc.wantCharts {
				wantSet[n] = true
			}
			if len(gotNames) != len(tc.wantCharts) {
				t.Errorf("charts after sync: got %v, want %v", gotNames, tc.wantCharts)
			} else {
				for _, n := range gotNames {
					if !wantSet[n] {
						t.Errorf("unexpected chart %q in result %v", n, gotNames)
					}
				}
			}

			// Check extensions values.
			var extValues *apiextensionsv1.JSON
			for _, ch := range pc.Spec.Charts {
				if ch.ChartName == "extensions" {
					extValues = ch.HelmValues
					break
				}
			}
			if tc.wantExtensions == nil {
				if extValues != nil {
					gotMap := unmarshal(t, extValues)
					// allow non-nil only if all keys match expected (empty map case)
					if len(gotMap) != 0 {
						t.Errorf("expected no extensions values, got %s", extValues.Raw)
					}
				}
				return
			}
			if extValues == nil {
				t.Fatalf("expected extensions values, got nil")
			}
			gotMap := unmarshal(t, extValues)
			wantRaw, _ := json.Marshal(tc.wantExtensions)
			// Check each expected key individually for clearer errors.
			for k, wantVal := range tc.wantExtensions {
				gotVal, ok := gotMap[k]
				if !ok {
					t.Errorf("extensions values missing key %q; got %s", k, extValues.Raw)
					continue
				}
				a, _ := json.Marshal(wantVal)
				b, _ := json.Marshal(gotVal)
				if !bytes.Equal(a, b) {
					t.Errorf("extensions[%q]: want %s, got %s", k, a, b)
				}
			}
			_ = wantRaw
		})
	}
}

func TestMergeHelmValues(t *testing.T) {
	tests := []struct {
		name    string
		base    *apiextensionsv1.JSON
		overlay *apiextensionsv1.JSON
		want    map[string]any
	}{
		{
			name:    "nil overlay returns base",
			base:    jsonOf(t, map[string]any{"a": 1}),
			overlay: nil,
			want:    map[string]any{"a": float64(1)},
		},
		{
			name:    "nil base returns overlay",
			base:    nil,
			overlay: jsonOf(t, map[string]any{"b": 2}),
			want:    map[string]any{"b": float64(2)},
		},
		{
			name:    "both nil returns nil",
			base:    nil,
			overlay: nil,
			want:    nil,
		},
		{
			name:    "overlay adds new keys",
			base:    jsonOf(t, map[string]any{"a": 1}),
			overlay: jsonOf(t, map[string]any{"b": 2}),
			want:    map[string]any{"a": float64(1), "b": float64(2)},
		},
		{
			name:    "overlay scalar overwrites base",
			base:    jsonOf(t, map[string]any{"a": 1}),
			overlay: jsonOf(t, map[string]any{"a": 99}),
			want:    map[string]any{"a": float64(99)},
		},
		{
			name:    "nested maps are merged recursively",
			base:    jsonOf(t, map[string]any{"x": map[string]any{"a": 1, "b": 2}}),
			overlay: jsonOf(t, map[string]any{"x": map[string]any{"b": 99, "c": 3}}),
			want:    map[string]any{"x": map[string]any{"a": float64(1), "b": float64(99), "c": float64(3)}},
		},
		{
			name:    "secret keys win over configmap keys",
			base:    jsonOf(t, map[string]any{"secrets": map[string]any{"db": map[string]any{"password": "old"}}}),
			overlay: jsonOf(t, map[string]any{"secrets": map[string]any{"db": map[string]any{"password": "new"}}}),
			want:    map[string]any{"secrets": map[string]any{"db": map[string]any{"password": "new"}}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := mergeHelmValues(tc.base, tc.overlay)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.want == nil {
				if got != nil {
					t.Errorf("want nil, got %s", got.Raw)
				}
				return
			}
			gotMap := unmarshal(t, got)
			wantRaw, _ := json.Marshal(tc.want)
			gotRaw, _ := json.Marshal(gotMap)
			if !bytes.Equal(wantRaw, gotRaw) {
				t.Errorf("want %s, got %s", wantRaw, gotRaw)
			}
		})
	}
}

func TestDataToJSON(t *testing.T) {
	tests := []struct {
		name    string
		input   []byte
		wantNil bool
		wantKey string
		wantVal any
	}{
		{
			name:    "empty input returns nil",
			input:   nil,
			wantNil: true,
		},
		{
			name:    "valid JSON passes through",
			input:   []byte(`{"foo":"bar"}`),
			wantKey: "foo",
			wantVal: "bar",
		},
		{
			name:    "valid YAML is converted",
			input:   []byte("foo: bar\n"),
			wantKey: "foo",
			wantVal: "bar",
		},
		{
			name:    "nested YAML is converted",
			input:   []byte("extensions_cfg:\n  key: val\n"),
			wantKey: "extensions_cfg",
			wantVal: map[string]any{"key": "val"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := dataToJSON(tc.input)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantNil {
				if got != nil {
					t.Errorf("want nil, got %s", got.Raw)
				}
				return
			}
			m := unmarshal(t, got)
			val, ok := m[tc.wantKey]
			if !ok {
				t.Errorf("key %q missing from result %s", tc.wantKey, got.Raw)
				return
			}
			wantRaw, _ := json.Marshal(tc.wantVal)
			gotRaw, _ := json.Marshal(val)
			if !bytes.Equal(wantRaw, gotRaw) {
				t.Errorf("key %q: want %s, got %s", tc.wantKey, wantRaw, gotRaw)
			}
		})
	}
}

func TestIsExternalDatabase(t *testing.T) {
	tests := []struct {
		name  string
		input map[string]any
		want  bool
	}{
		{
			name:  "empty map returns false",
			input: map[string]any{},
			want:  false,
		},
		{
			name:  "no secrets key returns false",
			input: map[string]any{"other": map[string]any{}},
			want:  false,
		},
		{
			name:  "secrets without delivery-db returns false",
			input: map[string]any{"secrets": map[string]any{}},
			want:  false,
		},
		{
			name: "delivery-db entry without hostname field returns false",
			input: map[string]any{"secrets": map[string]any{
				"delivery-db": map[string]any{
					"local": map[string]any{"username": "postgres", "password": "secret"},
				},
			}},
			want: false,
		},
		{
			name: "delivery-db entry with empty hostname returns false",
			input: map[string]any{"secrets": map[string]any{
				"delivery-db": map[string]any{
					"local": map[string]any{"hostname": ""},
				},
			}},
			want: false,
		},
		{
			name: "delivery-db entry with hostname returns true",
			input: map[string]any{"secrets": map[string]any{
				"delivery-db": map[string]any{
					"local": map[string]any{"hostname": "pg.example.com", "username": "u", "password": "p"},
				},
			}},
			want: true,
		},
		{
			name: "non-map entry in delivery-db is skipped and returns false",
			input: map[string]any{"secrets": map[string]any{
				"delivery-db": map[string]any{
					"local": "not-a-map",
				},
			}},
			want: false,
		},
		{
			name: "multiple entries, only one with hostname returns true",
			input: map[string]any{"secrets": map[string]any{
				"delivery-db": map[string]any{
					"no-host":   map[string]any{"username": "u", "password": "p"},
					"with-host": map[string]any{"username": "u", "password": "p", "hostname": "pg.example.com"},
				},
			}},
			want: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := isExternalDatabase(tc.input)
			if got != tc.want {
				t.Errorf("isExternalDatabase(%v) = %v, want %v", tc.input, got, tc.want)
			}
		})
	}
}

func TestExcludeChartByName(t *testing.T) {
	makeCharts := func(names ...string) []apiv1alpha1.ODGChart {
		charts := make([]apiv1alpha1.ODGChart, len(names))
		for i, n := range names {
			charts[i] = apiv1alpha1.ODGChart{ChartName: n}
		}
		return charts
	}

	tests := []struct {
		name   string
		charts []apiv1alpha1.ODGChart
		remove string
		want   []string
	}{
		{
			name:   "removes present chart",
			charts: makeCharts("bootstrapping", "delivery-db", "extensions"),
			remove: "delivery-db",
			want:   []string{"bootstrapping", "extensions"},
		},
		{
			name:   "absent chart name leaves slice unchanged",
			charts: makeCharts("bootstrapping", "extensions"),
			remove: "delivery-db",
			want:   []string{"bootstrapping", "extensions"},
		},
		{
			name:   "empty slice returns empty slice",
			charts: makeCharts(),
			remove: "delivery-db",
			want:   []string{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := excludeChartByName(tc.charts, tc.remove)
			if len(got) != len(tc.want) {
				t.Fatalf("removeChart returned %d charts, want %d", len(got), len(tc.want))
			}
			for i, c := range got {
				if c.ChartName != tc.want[i] {
					t.Errorf("index %d: got %q, want %q", i, c.ChartName, tc.want[i])
				}
			}
		})
	}
}

func TestResourceStatus(t *testing.T) {
	tests := []struct {
		name       string
		generation int64
		conditions []metav1.Condition
		wantPhase  apiv1alpha1.InstancePhase
		wantMsg    string
	}{
		{
			name:      "no conditions",
			wantPhase: apiv1alpha1.Progressing,
		},
		{
			name:       "ready",
			conditions: []metav1.Condition{{Type: meta.ReadyCondition, Status: metav1.ConditionTrue}},
			wantPhase:  apiv1alpha1.Ready,
		},
		{
			name:       "not ready carries message",
			conditions: []metav1.Condition{{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Message: "install failed"}},
			wantPhase:  apiv1alpha1.Progressing,
			wantMsg:    "install failed",
		},
		{
			name: "stalled carries stalled message",
			conditions: []metav1.Condition{
				{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Message: "install failed"},
				{Type: meta.StalledCondition, Status: metav1.ConditionTrue, Message: "install retries exhausted"},
			},
			wantPhase: apiv1alpha1.Failed,
			wantMsg:   "install retries exhausted",
		},
		{
			name:       "ready of an older generation",
			generation: 2,
			conditions: []metav1.Condition{{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, ObservedGeneration: 1}},
			wantPhase:  apiv1alpha1.Progressing,
			wantMsg:    "Waiting for Flux to reconcile the latest changes",
		},
		{
			name:       "stalled of an older generation",
			generation: 2,
			conditions: []metav1.Condition{
				{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, ObservedGeneration: 1},
				{Type: meta.StalledCondition, Status: metav1.ConditionTrue, ObservedGeneration: 1},
			},
			wantPhase: apiv1alpha1.Progressing,
			wantMsg:   "Waiting for Flux to reconcile the latest changes",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			phase, msg := resourceStatus(tc.generation, tc.conditions)
			if phase != tc.wantPhase {
				t.Errorf("phase: got %q, want %q", phase, tc.wantPhase)
			}
			if msg != tc.wantMsg {
				t.Errorf("message: got %q, want %q", msg, tc.wantMsg)
			}
		})
	}
}

func TestReadinessResult(t *testing.T) {
	tests := []struct {
		name             string
		allReady         bool
		resources        []apiv1alpha1.ManagedResource
		wantRequeueAfter time.Duration
		wantPhase        string
		wantReason       string
		wantURLs         bool
	}{
		{
			name:      "all ready",
			allReady:  true,
			resources: []apiv1alpha1.ManagedResource{{Phase: apiv1alpha1.Ready}, {Phase: apiv1alpha1.Ready}},
			wantPhase: serviceprovider.StatusPhaseReady,
			wantURLs:  true,
		},
		{
			name:             "one progressing",
			resources:        []apiv1alpha1.ManagedResource{{Phase: apiv1alpha1.Ready}, {Phase: apiv1alpha1.Progressing}},
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
			wantReason:       "Reconciling",
		},
		{
			name:       "one stalled",
			resources:  []apiv1alpha1.ManagedResource{{Phase: apiv1alpha1.Ready}, {Phase: apiv1alpha1.Failed}},
			wantPhase:  serviceprovider.StatusPhaseProgressing,
			wantReason: "Stalled",
		},
		{
			name: "stalled HelmRelease while the OCIRepository is progressing",
			resources: []apiv1alpha1.ManagedResource{
				managedResource(ociRepositoryKind, apiv1alpha1.Progressing),
				managedResource(helmReleaseKind, apiv1alpha1.Failed),
			},
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
			wantReason:       "Reconciling",
		},
		{
			name: "stalled OCIRepository while the HelmRelease is progressing",
			resources: []apiv1alpha1.ManagedResource{
				managedResource(ociRepositoryKind, apiv1alpha1.Failed),
				managedResource(helmReleaseKind, apiv1alpha1.Progressing),
			},
			wantPhase:  serviceprovider.StatusPhaseProgressing,
			wantReason: "Stalled",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			obj := &apiv1alpha1.ODG{}
			res := readinessResult(obj, tc.allReady, tc.resources, ".example.com")
			if res.RequeueAfter != tc.wantRequeueAfter {
				t.Errorf("RequeueAfter: got %v, want %v", res.RequeueAfter, tc.wantRequeueAfter)
			}
			if obj.Status.Phase != tc.wantPhase {
				t.Errorf("phase: got %q, want %q", obj.Status.Phase, tc.wantPhase)
			}
			if tc.wantReason != "" {
				cond := apimeta.FindStatusCondition(obj.Status.Conditions, serviceprovider.ServiceProviderConditionReady)
				if cond == nil || cond.Reason != tc.wantReason {
					t.Errorf("Ready condition reason: got %+v, want %q", cond, tc.wantReason)
				}
			}
			if gotURLs := obj.Status.DeliveryServiceURL != ""; gotURLs != tc.wantURLs {
				t.Errorf("delivery service URL set: got %v, want %v", gotURLs, tc.wantURLs)
			}
		})
	}
}

func managedResource(kind string, phase apiv1alpha1.InstancePhase) apiv1alpha1.ManagedResource {
	return apiv1alpha1.ManagedResource{TypedObjectReference: corev1.TypedObjectReference{Kind: kind}, Phase: phase}
}

func TestHelmReleaseStatus(t *testing.T) {
	const (
		currentRevision = "0.2.0@sha256:current"
		currentDigest   = "sha256:current"
		previousDigest  = "sha256:previous"
		latestCurrent   = "latest@sha256:current"
		latestPrevious  = "latest@sha256:previous"
	)
	readyConditions := []metav1.Condition{{Type: meta.ReadyCondition, Status: metav1.ConditionTrue}}
	stalledConditions := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionFalse},
		{Type: meta.StalledCondition, Status: metav1.ConditionTrue, Message: "upgrade retries exhausted"},
	}
	stalledWithReadyMessage := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Message: "boom"},
		{Type: meta.StalledCondition, Status: metav1.ConditionTrue, Message: "upgrade retries exhausted"},
	}
	tests := []struct {
		name        string
		conditions  []metav1.Condition
		hrDigest    string
		ociRevision string
		wantPhase   apiv1alpha1.InstancePhase
		wantMsg     string
	}{
		{
			name:        "ready for the current chart",
			conditions:  readyConditions,
			hrDigest:    currentDigest,
			ociRevision: currentRevision,
			wantPhase:   apiv1alpha1.Ready,
		},
		{
			name:        "ready for the previous chart",
			conditions:  readyConditions,
			hrDigest:    previousDigest,
			ociRevision: currentRevision,
			wantPhase:   apiv1alpha1.Progressing,
			wantMsg:     "Waiting for Flux to apply the current chart",
		},
		{
			name:        "stalled on the current chart",
			conditions:  stalledConditions,
			hrDigest:    currentDigest,
			ociRevision: currentRevision,
			wantPhase:   apiv1alpha1.Failed,
			wantMsg:     "upgrade retries exhausted",
		},
		{
			name:        "stalled on the previous chart",
			conditions:  stalledConditions,
			hrDigest:    previousDigest,
			ociRevision: currentRevision,
			wantPhase:   apiv1alpha1.Progressing,
			wantMsg:     "Waiting for Flux to apply the current chart",
		},
		{
			name:        "stalled on the previous chart keeps Flux's Ready message",
			conditions:  stalledWithReadyMessage,
			hrDigest:    previousDigest,
			ociRevision: currentRevision,
			wantPhase:   apiv1alpha1.Progressing,
			wantMsg:     "Waiting for Flux to apply the current chart: boom",
		},
		{
			name:        "ready for the current chart with a non-semver tag",
			conditions:  readyConditions,
			hrDigest:    latestCurrent,
			ociRevision: latestCurrent,
			wantPhase:   apiv1alpha1.Ready,
		},
		{
			name:        "ready for the previous chart with a non-semver tag",
			conditions:  readyConditions,
			hrDigest:    latestPrevious,
			ociRevision: latestCurrent,
			wantPhase:   apiv1alpha1.Progressing,
			wantMsg:     "Waiting for Flux to apply the current chart",
		},
		{
			name:        "stalled before any attempt",
			conditions:  stalledWithReadyMessage,
			hrDigest:    "",
			ociRevision: currentRevision,
			wantPhase:   apiv1alpha1.Failed,
			wantMsg:     "upgrade retries exhausted",
		},
		{
			name:       "no artifact keeps the HelmRelease verdict",
			conditions: stalledConditions,
			wantPhase:  apiv1alpha1.Failed,
			wantMsg:    "upgrade retries exhausted",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hr := &helmv2.HelmRelease{Status: helmv2.HelmReleaseStatus{Conditions: tc.conditions, LastAttemptedRevisionDigest: tc.hrDigest}}
			ociRepo := &sourcev1.OCIRepository{}
			if tc.ociRevision != "" {
				ociRepo.Status.Artifact = &meta.Artifact{Revision: tc.ociRevision}
			}
			phase, msg := helmReleaseStatus(hr, ociRepo)
			if phase != tc.wantPhase {
				t.Errorf("phase: got %q, want %q", phase, tc.wantPhase)
			}
			if msg != tc.wantMsg {
				t.Errorf("message: got %q, want %q", msg, tc.wantMsg)
			}
		})
	}
}

func TestArtifactDigest(t *testing.T) {
	for revision, want := range map[string]string{
		"0.2.0@sha256:abc": "sha256:abc",
		"sha256:abc":       "sha256:abc",
	} {
		if got := artifactDigest(revision); got != want {
			t.Errorf("artifactDigest(%q): got %q, want %q", revision, got, want)
		}
	}
}

func TestAttemptedArtifact(t *testing.T) {
	tests := []struct {
		lastAttempted, revision string
		want                    bool
	}{
		{"sha256:a", "3.0.0@sha256:a", true},
		{"latest@sha256:a", "latest@sha256:a", true},
		{"sha256:a", "sha256:a", true},
		{"sha256:b", "latest@sha256:a", false},
		{"sha256:b", "3.0.0@sha256:a", false},
	}
	for _, tc := range tests {
		if got := attemptedArtifact(tc.lastAttempted, tc.revision); got != tc.want {
			t.Errorf("attemptedArtifact(%q, %q): got %v, want %v", tc.lastAttempted, tc.revision, got, tc.want)
		}
	}
}
