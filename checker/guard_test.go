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

	"git.happydns.org/netguard"
)

func TestGuardFromContext(t *testing.T) {
	if g := GuardFromContext(context.Background()); g != nil {
		t.Errorf("GuardFromContext(empty context) = %v, want nil", g)
	}

	g, err := netguard.New("test", "-test", []string{"10.0.0.0/8"})
	if err != nil {
		t.Fatalf("netguard.New() => %v", err)
	}
	if got := GuardFromContext(WithGuard(context.Background(), g)); got != g {
		t.Errorf("GuardFromContext(WithGuard(g)) = %p, want %p", got, g)
	}
}

func TestIsAdminOption(t *testing.T) {
	if IsAdminOption(context.Background(), "apiURL") {
		t.Error("IsAdminOption(empty context) = true, want false")
	}

	ctx := WithAdminOptions(context.Background(), "apiURL", "endpoint")
	for _, id := range []string{"apiURL", "endpoint"} {
		if !IsAdminOption(ctx, id) {
			t.Errorf("IsAdminOption(%q) = false, want true", id)
		}
	}
	if IsAdminOption(ctx, "domain") {
		t.Error("IsAdminOption(\"domain\") = true for an option not certified")
	}

	if IsAdminOption(WithAdminOptions(ctx, "domain"), "apiURL") {
		t.Error("a later WithAdminOptions kept \"apiURL\": it must replace the set")
	}
	if IsAdminOption(WithAdminOptions(ctx), "apiURL") {
		t.Error("WithAdminOptions() with no id kept \"apiURL\"")
	}
}
