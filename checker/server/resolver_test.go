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
	"slices"
	"testing"

	"git.happydns.org/checker-sdk-go/checker"
	"git.happydns.org/checker-sdk-go/checker/resolver"
)

func TestDefaultResolvers(t *testing.T) {
	tests := []struct {
		name    string
		flags   []string
		env     string
		want    []string
		wantErr bool
	}{
		{name: "environment", env: "192.0.2.1, 192.0.2.2:5353", want: []string{"192.0.2.1:53", "192.0.2.2:5353"}},
		{name: "flags add to the environment", flags: []string{"192.0.2.3"}, env: "192.0.2.1", want: []string{"192.0.2.1:53", "192.0.2.3:53"}},
		{name: "repeated flags accumulate", flags: []string{"192.0.2.1", "2001:db8::1"}, want: []string{"192.0.2.1:53", "[2001:db8::1]:53"}},
		{name: "none clears the environment", flags: []string{"none, 192.0.2.3"}, env: "192.0.2.1", want: []string{"192.0.2.3:53"}},
		{name: "invalid entry", env: "dns.example.com", wantErr: true},
		{name: "invalid flag entry", flags: []string{"192.0.2.0/24"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := defaultResolvers(tt.flags, tt.env)
			if (err != nil) != tt.wantErr {
				t.Fatalf("defaultResolvers(%q, %q) error = %v, wantErr %v", tt.flags, tt.env, err, tt.wantErr)
			}
			if !tt.wantErr && !slices.Equal(got, tt.want) {
				t.Errorf("defaultResolvers(%q, %q) = %q, want %q", tt.flags, tt.env, got, tt.want)
			}
		})
	}
}

// With nothing set, the server falls back on the machine's resolvers: the
// list is never empty.
func TestDefaultResolvers_NothingSet(t *testing.T) {
	got, err := defaultResolvers(nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 {
		t.Error("defaultResolvers with nothing set returned no resolver")
	}
	if system, err := resolver.System(); err == nil && !slices.Equal(got, system) {
		t.Errorf("defaultResolvers with nothing set = %q, want resolv.conf's %q", got, system)
	}
}

func TestResolverList_Set(t *testing.T) {
	var l resolverList
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Var(&l, resolverFlag, "")
	if err := fs.Parse([]string{"-" + resolverFlag, "192.0.2.1", "-" + resolverFlag, "none,192.0.2.2"}); err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got, want := l.String(), "192.0.2.1,none,192.0.2.2"; got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}
	if err := fs.Parse([]string{"-" + resolverFlag, "dns.example.com"}); err == nil {
		t.Error("Parse accepted dns.example.com, want an error at parse time")
	}
	if (*resolverList)(nil).String() != "" {
		t.Error("String() on a nil list is not empty")
	}
}

func TestServer_Collect_RunsWithResolver(t *testing.T) {
	t.Setenv(outboundEnv, "")
	t.Setenv(resolverEnv, "192.0.2.53")
	var seen *resolver.Resolver
	p := &testProvider{
		key: "test",
		collectFn: func(ctx context.Context, opts checker.CheckerOptions) (any, error) {
			seen = resolver.FromContext(ctx)
			return nil, nil
		},
	}

	srv := newTestServer(p)
	doRequest(srv.Handler(), "POST", "/collect", checker.ExternalCollectRequest{Key: "test"}, nil)
	if seen == nil || !slices.Equal(seen.Servers(), []string{"192.0.2.53:53"}) || !seen.Trusted() {
		t.Errorf("Collect ran with resolver %v, want the trusted 192.0.2.53:53 set in %s", seen, resolverEnv)
	}
}
