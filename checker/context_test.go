// Copyright 2020-2026 The happyDomain Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package checker

import (
	"context"
	"testing"
)

func TestWithEnabledRules_NilIsPassthrough(t *testing.T) {
	base := context.Background()
	got := WithEnabledRules(base, nil)
	if got != base {
		t.Error("WithEnabledRules(ctx, nil) should return the original context unchanged")
	}
	if m := EnabledRulesFromContext(got); m != nil {
		t.Errorf("EnabledRulesFromContext = %v, want nil", m)
	}
}

func TestEnabledRulesFromContext_RoundTrip(t *testing.T) {
	in := map[string]bool{"a": true, "b": false}
	ctx := WithEnabledRules(context.Background(), in)

	got := EnabledRulesFromContext(ctx)
	if len(got) != len(in) {
		t.Fatalf("EnabledRulesFromContext returned %d entries, want %d", len(got), len(in))
	}
	for k, want := range in {
		if got[k] != want {
			t.Errorf("EnabledRulesFromContext()[%q] = %v, want %v", k, got[k], want)
		}
	}
}

func TestEnabledRulesFromContext_Absent(t *testing.T) {
	if m := EnabledRulesFromContext(context.Background()); m != nil {
		t.Errorf("EnabledRulesFromContext on a bare context = %v, want nil", m)
	}
}

// TestEnabledRulesFromContext_ForeignValue guards the type assertion: an
// unrelated value stored under a different key must not be mistaken for the
// enabled-rules map.
func TestEnabledRulesFromContext_ForeignValue(t *testing.T) {
	type otherKey struct{}
	ctx := context.WithValue(context.Background(), otherKey{}, map[string]bool{"a": false})
	if m := EnabledRulesFromContext(ctx); m != nil {
		t.Errorf("EnabledRulesFromContext = %v, want nil for a foreign context value", m)
	}
}

// TestRuleEnabled covers the documented fail-open semantics: absent map or
// absent rule both mean "enabled". Only an explicit false disables a rule.
func TestRuleEnabled(t *testing.T) {
	tests := []struct {
		name    string
		enabled map[string]bool
		rule    string
		want    bool
	}{
		{"nil map runs everything", nil, "anything", true},
		{"empty map runs everything", map[string]bool{}, "anything", true},
		{"rule explicitly enabled", map[string]bool{"a": true}, "a", true},
		{"rule explicitly disabled", map[string]bool{"a": false}, "a", false},
		{"rule absent from a non-empty map", map[string]bool{"a": false}, "b", true},
		{"empty rule name absent", map[string]bool{"a": false}, "", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithEnabledRules(context.Background(), tc.enabled)
			if got := RuleEnabled(ctx, tc.rule); got != tc.want {
				t.Errorf("RuleEnabled(%q) with %v = %v, want %v", tc.rule, tc.enabled, got, tc.want)
			}
		})
	}
}

// TestRuleEnabled_BareContext verifies a provider called outside the SDK
// server (in-process host, unit test, …) still sees every rule as enabled.
func TestRuleEnabled_BareContext(t *testing.T) {
	if !RuleEnabled(context.Background(), "whatever") {
		t.Error("RuleEnabled on a bare context = false, want true (fail open)")
	}
}
