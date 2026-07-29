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

import "testing"

func TestJoinRelative(t *testing.T) {
	tests := []struct {
		name   string
		in     string
		origin string
		want   string
	}{
		{"relative name", "www", "example.com", "www.example.com"},
		{"multi-label relative name", "a.b", "example.com", "a.b.example.com"},
		{"empty name is the origin", "", "example.com", "example.com"},
		{"at sign is the origin", "@", "example.com", "example.com"},
		{"name equal to origin", "example.com", "example.com", "example.com"},
		{"name already suffixed by origin", "www.example.com", "example.com", "www.example.com"},
		{"empty origin returns name", "www", "", "www"},
		{"empty origin and empty name", "", "", ""},
		{"trailing dot on origin", "www", "example.com.", "www.example.com"},
		{"trailing dot on name", "www.", "example.com", "www.example.com"},
		{"trailing dot on both", "www.", "example.com.", "www.example.com"},
		{"absolute name with trailing dot", "www.example.com.", "example.com.", "www.example.com"},
		{"origin-only trailing dot yields empty origin", "www", ".", "www"},
		// A name merely *containing* the origin is not suffixed by it:
		// "example.commercial" must not be mistaken for a child of
		// "example.com" (the suffix test includes the separating dot).
		{"lookalike suffix is not a suffix", "example.commercial", "example.com", "example.commercial.example.com"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := JoinRelative(tc.in, tc.origin); got != tc.want {
				t.Errorf("JoinRelative(%q, %q) = %q, want %q", tc.in, tc.origin, got, tc.want)
			}
		})
	}
}

// TestJoinRelative_Idempotent verifies the documented round-trip property:
// re-joining an already absolute name against the same origin is a no-op.
func TestJoinRelative_Idempotent(t *testing.T) {
	for _, name := range []string{"www", "@", "", "a.b.c"} {
		once := JoinRelative(name, "example.com")
		twice := JoinRelative(once, "example.com")
		if once != twice {
			t.Errorf("JoinRelative not idempotent for %q: %q then %q", name, once, twice)
		}
	}
}
