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
	"context"
	"flag"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"testing"

	"git.happydns.org/checker-sdk-go/checker"
	"git.happydns.org/netguard"
)

func TestOutboundGuard(t *testing.T) {
	tests := []struct {
		name    string
		flags   []string
		env     string
		allowed []string
		refused []string
		wantErr bool
	}{
		{name: "nothing set", refused: []string{"127.0.0.1", "10.0.0.1", "169.254.169.254"}, allowed: []string{"1.1.1.1"}},
		{name: "environment", env: "127.0.0.1, 10.0.0.0/8", allowed: []string{"127.0.0.1", "10.2.3.4"}, refused: []string{"192.168.1.1"}},
		{name: "flags add to the environment", flags: []string{"192.168.1.0/24"}, env: "10.0.0.0/8", allowed: []string{"192.168.1.1", "10.0.0.1"}, refused: []string{"127.0.0.1"}},
		{name: "repeated flags accumulate", flags: []string{"10.0.0.53", "192.168.1.0/24"}, allowed: []string{"10.0.0.53", "192.168.1.1"}, refused: []string{"10.0.0.54"}},
		{name: "none in the environment", env: "none", allowed: []string{"1.1.1.1"}, refused: []string{"127.0.0.1"}},
		{name: "none clears the environment", flags: []string{"none"}, env: "10.0.0.0/8", refused: []string{"10.0.0.1"}},
		{name: "none clears what precedes it", flags: []string{"10.0.0.1", "NONE, 127.0.0.1"}, env: "192.168.1.1", allowed: []string{"127.0.0.1"}, refused: []string{"10.0.0.1", "192.168.1.1"}},
		{name: "empty flag keeps the environment", flags: []string{""}, env: "10.0.0.0/8", allowed: []string{"10.0.0.1"}},
		{name: "invalid entry", env: "example.com", wantErr: true},
		{name: "invalid flag entry", flags: []string{"10.0.0.1/8"}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g, err := outboundGuard(tt.flags, tt.env)
			if (err != nil) != tt.wantErr {
				t.Fatalf("outboundGuard(%q, %q) error = %v, wantErr %v", tt.flags, tt.env, err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			for _, a := range tt.allowed {
				if !g.AllowsAddr(netip.MustParseAddr(a)) {
					t.Errorf("outboundGuard(%q, %q) refuses %s", tt.flags, tt.env, a)
				}
			}
			for _, a := range tt.refused {
				if g.AllowsAddr(netip.MustParseAddr(a)) {
					t.Errorf("outboundGuard(%q, %q) allows %s", tt.flags, tt.env, a)
				}
			}
		})
	}
}

func TestTargetList_Set(t *testing.T) {
	var l targetList
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Var(&l, outboundFlag, "")
	if err := fs.Parse([]string{"-" + outboundFlag, "10.0.0.53", "-" + outboundFlag, "none,192.168.1.0/24"}); err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got, want := l.String(), "10.0.0.53,none,192.168.1.0/24"; got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}
	if err := fs.Parse([]string{"-" + outboundFlag, "example.com"}); err == nil {
		t.Error("Parse accepted example.com, want an error at parse time")
	}
	if (*targetList)(nil).String() != "" {
		t.Error("String() on a nil list is not empty")
	}
}

// assertGuarded fails unless g exists and refuses loopback.
func assertGuarded(t *testing.T, g *netguard.Guard, where string) {
	t.Helper()
	if g == nil {
		t.Fatalf("%s ran without a guard in its context", where)
	}
	if g.AllowsAddr(netip.MustParseAddr("127.0.0.1")) {
		t.Errorf("%s ran under a guard that allows loopback", where)
	}
}

func TestServer_Collect_RunsUnderGuard(t *testing.T) {
	t.Setenv(outboundEnv, "")
	var seen *netguard.Guard
	certified := false
	p := &testProvider{
		key: "test",
		collectFn: func(ctx context.Context, opts checker.CheckerOptions) (any, error) {
			seen = checker.GuardFromContext(ctx)
			certified = checker.IsAdminOption(ctx, "endpoint")
			return nil, nil
		},
	}

	srv := newTestServer(p)
	doRequest(srv.Handler(), "POST", "/collect", checker.ExternalCollectRequest{
		Key:     "test",
		Options: checker.CheckerOptions{"endpoint": "http://127.0.0.1/"},
	}, nil)
	assertGuarded(t, seen, "Collect")
	// Nothing in a request proves who chose its options.
	if certified {
		t.Error("/collect certified an admin option: only happyDomain may")
	}
}

// An embedder may mount Handler behind middleware that certifies admin
// options: the server must drop that set, as nothing in the request proves
// the administrator chose the values it carries.
func TestServer_Collect_DropsIncomingAdminOptions(t *testing.T) {
	t.Setenv(outboundEnv, "")
	certified := false
	p := &testProvider{
		key: "test",
		collectFn: func(ctx context.Context, opts checker.CheckerOptions) (any, error) {
			certified = checker.IsAdminOption(ctx, "endpoint")
			return nil, nil
		},
	}

	srv := newTestServer(p)
	embedder := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := checker.WithAdminOptions(r.Context(), "endpoint")
		srv.Handler().ServeHTTP(w, r.WithContext(ctx))
	})
	doRequest(embedder, "POST", "/collect", checker.ExternalCollectRequest{
		Key:     "test",
		Options: checker.CheckerOptions{"endpoint": "http://169.254.169.254/"},
	}, nil)
	if certified {
		t.Error("/collect kept an admin option the incoming context certified")
	}
}

func TestServer_GuardFollowsEnvironment(t *testing.T) {
	t.Setenv(outboundEnv, "127.0.0.1")

	var seen *netguard.Guard
	p := &testProvider{
		key: "test",
		collectFn: func(ctx context.Context, opts checker.CheckerOptions) (any, error) {
			seen = checker.GuardFromContext(ctx)
			return nil, nil
		},
	}

	srv := newTestServer(p)
	doRequest(srv.Handler(), "POST", "/collect", checker.ExternalCollectRequest{Key: "test"}, nil)
	if seen == nil || !seen.AllowsAddr(netip.MustParseAddr("127.0.0.1")) {
		t.Errorf("Collect ran under %v, want a guard allowing the 127.0.0.1 listed in %s", seen, outboundEnv)
	}
}

// The human form is the one route anyone can reach without happyDomain in
// front: it must run under the same guard as /collect.
func TestCheck_Submit_RunsUnderGuard(t *testing.T) {
	t.Setenv(outboundEnv, "")
	var seenCollect, seenParse *netguard.Guard
	certified := false
	p := &interactiveProvider{
		testProvider: &testProvider{
			key: "test",
			collectFn: func(ctx context.Context, opts checker.CheckerOptions) (any, error) {
				seenCollect = checker.GuardFromContext(ctx)
				certified = checker.IsAdminOption(ctx, "endpoint")
				return nil, nil
			},
		},
		parseFn: func(r *http.Request) (checker.CheckerOptions, error) {
			seenParse = checker.GuardFromContext(r.Context())
			return checker.CheckerOptions{}, nil
		},
	}

	srv := New(p)
	postForm(srv.Handler(), "/check", url.Values{"domain": {"example.com"}})
	assertGuarded(t, seenParse, "ParseForm")
	assertGuarded(t, seenCollect, "Collect")
	if certified {
		t.Error("/check certified an admin option: the visitor typed every option")
	}
}
