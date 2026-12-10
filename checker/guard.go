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

	"git.happydns.org/netguard"
)

type guardCtxKey struct{}

// WithGuard returns a context carrying the outbound policy a checker must
// apply to every destination it reaches: the addresses of the zone it checks,
// the hosts its user typed, and the URLs of its options. The one exception is
// an admin option the host certifies, see IsAdminOption.
//
// The host sets it: happyDomain for a checker loaded as a plugin, the SDK
// server for a standalone checker. A checker only reads it.
func WithGuard(ctx context.Context, g *netguard.Guard) context.Context {
	return context.WithValue(ctx, guardCtxKey{}, g)
}

// GuardFromContext returns the outbound policy set by WithGuard, or nil when
// there is none.
//
// Nil is safe to use as is: a nil *netguard.Guard applies the default policy,
// public addresses only. Dial through it rather than checking for nil:
//
//	dialer := checker.GuardFromContext(ctx).Dialer(timeout)
//	client := guardhttp.Client(checker.GuardFromContext(ctx), timeout)
//
// The HTTP client lives in git.happydns.org/netguard/guardhttp, so that a
// checker which does not speak HTTP does not link net/http.
func GuardFromContext(ctx context.Context) *netguard.Guard {
	g, _ := ctx.Value(guardCtxKey{}).(*netguard.Guard)
	return g
}

type adminOptionsCtxKey struct{}

// WithAdminOptions returns a context certifying that the options named by ids
// hold the value the administrator of the instance set: no user, domain,
// service or run setting replaced it. It replaces any set ctx already carried.
//
// Only a host that knows where each value comes from may call it: happyDomain,
// for a checker it loads as a plugin or builds in. The SDK server never does,
// since nothing in a request proves who chose its options.
func WithAdminOptions(ctx context.Context, ids ...string) context.Context {
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return context.WithValue(ctx, adminOptionsCtxKey{}, set)
}

// IsAdminOption reports whether the host certified, through WithAdminOptions,
// that option id holds the value the administrator of the instance set.
//
// Only then may a checker reach the destination the option names without
// going through GuardFromContext: the administrator chose it, as they would
// list it in -outbound-allowed-target. Any other value, an admin option a user
// overrode included, goes through the guard:
//
//	client := guardhttp.Client(checker.GuardFromContext(ctx), timeout)
//	if checker.IsAdminOption(ctx, "apiURL") {
//		client = &http.Client{Timeout: timeout}
//	}
func IsAdminOption(ctx context.Context, id string) bool {
	set, _ := ctx.Value(adminOptionsCtxKey{}).(map[string]struct{})
	_, ok := set[id]
	return ok
}
