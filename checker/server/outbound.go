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

package server

import (
	"flag"
	"net/http"
	"strings"

	"git.happydns.org/checker-sdk-go/checker"
	"git.happydns.org/checker-sdk-go/checker/resolver"
	"git.happydns.org/netguard"
)

// Same names as happyDomain's own setting, so one line in a deployment
// configures the server and every checker alike.
const (
	outboundEnv  = "HAPPYDOMAIN_OUTBOUND_ALLOWED_TARGET"
	outboundFlag = "outbound-allowed-target"
)

// outboundAllowedTarget is registered on the default flag set, like
// -healthcheck, so that every checker main gets it from its flag.Parse().
var outboundAllowedTarget targetList

func init() {
	flag.Var(&outboundAllowedTarget, outboundFlag,
		"IP address (or CIDR block) the checker may reach even though it is not "+
			"publicly routable; may be repeated or comma separated; adds to "+
			outboundEnv+"; use \"none\" to clear what the environment already set; "+
			"empty (default) allows public addresses only")
}

// targetList is the flag.Value behind -outbound-allowed-target. It keeps
// values unparsed: the environment, which comes first, is only read when
// the server is built.
type targetList struct {
	values []string
}

func (l *targetList) String() string {
	if l == nil {
		return ""
	}
	return strings.Join(l.values, ",")
}

// Set validates each entry right away, so that a typo is reported by
// flag.Parse with the usage, as happyDomain does, rather than later.
func (l *targetList) Set(value string) error {
	if _, err := targetEntries([]string{value}); err != nil {
		return err
	}
	l.values = append(l.values, value)
	return nil
}

// targetEntries flattens values in order; `none` drops every entry before it,
// as in happyDomain.
func targetEntries(values []string) ([]string, error) {
	entries := []string{}
	for _, value := range values {
		for item := range strings.SplitSeq(value, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			if strings.EqualFold(item, "none") {
				entries = []string{}
				continue
			}
			if _, err := netguard.New("checker", outboundFlag, []string{item}); err != nil {
				return nil, err
			}
			entries = append(entries, item)
		}
	}
	return entries, nil
}

// outboundGuard builds the policy of a standalone checker. As in happyDomain,
// the environment comes first and the flags add to it, in the order given:
// a `none` among the flags is how the command line narrows the environment.
func outboundGuard(flagValues []string, envValue string) (*netguard.Guard, error) {
	entries, err := targetEntries(append([]string{envValue}, flagValues...))
	if err != nil {
		return nil, err
	}
	return netguard.New("checker", "-"+outboundFlag+" or "+outboundEnv, entries)
}

// withGuard runs every request under the server's outbound policy and with its
// recursive resolvers. It applies to all routes rather than to /collect alone:
// /check, ParseForm and any route a checker registers dial on a user's behalf
// just the same.
//
// It also certifies no admin option, whatever the incoming context carried:
// nothing in a request proves who chose its options, so a set an embedder's
// middleware or BaseContext left there must not let a requester's value past
// the guard.
// Likewise, it always replaces any guard already in the context.
func (s *Server) withGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := checker.WithGuard(r.Context(), s.guard)
		ctx = checker.WithAdminOptions(ctx)
		ctx = resolver.WithContext(ctx, s.resolvers)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
