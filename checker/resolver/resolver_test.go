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

package resolver

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"git.happydns.org/checker-sdk-go/checker"
	"git.happydns.org/netguard"
	"github.com/miekg/dns"
)

const testTimeout = 2 * time.Second

// startDNS runs h on a loopback UDP listener, and a TCP one on the same port,
// and returns the "ip:port" to query.
func startDNS(t *testing.T, h dns.HandlerFunc) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := pc.LocalAddr().String()
	l, err := net.Listen("tcp", addr)
	if err != nil {
		pc.Close()
		t.Fatal(err)
	}
	for _, s := range []*dns.Server{{PacketConn: pc, Handler: h}, {Listener: l, Handler: h}} {
		started := make(chan struct{})
		s.NotifyStartedFunc = func() { close(started) }
		go s.ActivateAndServe()
		<-started
		t.Cleanup(func() { s.Shutdown() })
	}
	return addr
}

// startUDPOnly serves h over UDP only: nothing listens on TCP at its address.
func startUDPOnly(t *testing.T, h dns.HandlerFunc) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &dns.Server{PacketConn: pc, Handler: h}
	started := make(chan struct{})
	s.NotifyStartedFunc = func() { close(started) }
	go s.ActivateAndServe()
	<-started
	t.Cleanup(func() { s.Shutdown() })
	return pc.LocalAddr().String()
}

// answerA answers every A query with ip, and records whether RD was set.
func answerA(ip string, rd *atomic.Bool) dns.HandlerFunc {
	return func(w dns.ResponseWriter, req *dns.Msg) {
		if rd != nil {
			rd.Store(req.RecursionDesired)
		}
		m := new(dns.Msg)
		m.SetReply(req)
		m.RecursionAvailable = true
		q := req.Question[0]
		if q.Qtype == dns.TypeA {
			m.Answer = []dns.RR{&dns.A{
				Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
				A:   net.ParseIP(ip),
			}}
		}
		w.WriteMsg(m)
	}
}

// silentAddr returns a loopback UDP address nothing answers on.
func silentAddr(t *testing.T) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	return pc.LocalAddr().String()
}

func setResolvConf(t *testing.T, content string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "resolv.conf")
	if content != "" {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := resolvConfPath
	resolvConfPath = path
	t.Cleanup(func() { resolvConfPath = old })
}

func TestParse(t *testing.T) {
	tests := []struct {
		values  []string
		want    []string
		wantErr bool
	}{
		{values: nil, want: []string{}},
		{values: []string{"9.9.9.9"}, want: []string{"9.9.9.9:53"}},
		{values: []string{"9.9.9.9:5353"}, want: []string{"9.9.9.9:5353"}},
		{values: []string{"2001:db8::1"}, want: []string{"[2001:db8::1]:53"}},
		{values: []string{"[2001:db8::1]"}, want: []string{"[2001:db8::1]:53"}},
		{values: []string{"[2001:db8::1]:5353"}, want: []string{"[2001:db8::1]:5353"}},
		{values: []string{" 1.1.1.1 ,, 8.8.8.8", "9.9.9.9"}, want: []string{"1.1.1.1:53", "8.8.8.8:53", "9.9.9.9:53"}},
		{values: []string{"1.1.1.1", "NONE, 8.8.8.8"}, want: []string{"8.8.8.8:53"}},
		{values: []string{"1.1.1.1", "none"}, want: []string{}},
		{values: []string{"dns.example.com"}, wantErr: true},
		{values: []string{"1.1.1.1", "10.0.0.0/8"}, wantErr: true},
		{values: []string{"192.0.2.1:0"}, wantErr: true},
		{values: []string{"[2001:db8::1]:0"}, wantErr: true},
		{values: []string{"[1.1.1.1"}, wantErr: true},
		{values: []string{"1.1.1.1]"}, wantErr: true},
		{values: []string{"[2001:db8::1"}, wantErr: true},
		{values: []string{"[1.1.1.1]"}, wantErr: true},
	}
	for _, tt := range tests {
		got, err := Parse(tt.values...)
		if (err != nil) != tt.wantErr {
			t.Errorf("Parse(%q) error = %v, wantErr %v", tt.values, err, tt.wantErr)
			continue
		}
		if !tt.wantErr && !slices.Equal(got, tt.want) {
			t.Errorf("Parse(%q) = %q, want %q", tt.values, got, tt.want)
		}
	}
}

func TestSystem(t *testing.T) {
	setResolvConf(t, "# comment\nsearch example.com\nnameserver 192.0.2.1\nnameserver 2001:db8::53\noptions ndots:1\n")
	got, err := System()
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"192.0.2.1:53", "[2001:db8::53]:53"}; !slices.Equal(got, want) {
		t.Errorf("System() = %q, want %q", got, want)
	}

	setResolvConf(t, "search example.com\n")
	if _, err := System(); err == nil {
		t.Error("System() on a resolv.conf without nameserver: want an error")
	}

	setResolvConf(t, "")
	if _, err := System(); err == nil {
		t.Error("System() without a resolv.conf: want an error")
	}
}

func TestFromContext(t *testing.T) {
	setResolvConf(t, "nameserver 192.0.2.1\n")

	ctx := WithContext(context.Background(), []string{"192.0.2.53:53", "192.0.2.54:53"})
	if r := FromContext(ctx); !slices.Equal(r.Servers(), []string{"192.0.2.53:53", "192.0.2.54:53"}) || !r.Trusted() {
		t.Errorf("FromContext(host resolvers) = %q (trusted %v), want the host's, trusted", r.Servers(), r.Trusted())
	}

	for name, ctx := range map[string]context.Context{
		"no resolver in ctx":    context.Background(),
		"empty resolver in ctx": WithContext(context.Background(), nil),
	} {
		if r := FromContext(ctx); r.Server() != "192.0.2.1:53" || !r.Trusted() {
			t.Errorf("%s: FromContext = %q (trusted %v), want resolv.conf's, trusted", name, r.Servers(), r.Trusted())
		}
	}

	setResolvConf(t, "")
	if r := FromContext(context.Background()); r.Server() != Fallback || !r.Trusted() {
		t.Errorf("FromContext without resolv.conf = %q, want %s", r.Servers(), Fallback)
	}
}

func TestWithContext_Parses(t *testing.T) {
	ctx := WithContext(context.Background(), []string{"9.9.9.9, 2001:db8::1", "192.0.2.53:5353", "bogus"})
	want := []string{"9.9.9.9:53", "[2001:db8::1]:53", "192.0.2.53:5353", "bogus"}
	if got := FromContext(ctx).Servers(); !slices.Equal(got, want) {
		t.Errorf("WithContext servers = %q, want %q", got, want)
	}

	setResolvConf(t, "nameserver 192.0.2.1\n")
	if r := FromContext(WithContext(context.Background(), []string{"9.9.9.9", "none"})); r.Server() != "192.0.2.1:53" {
		t.Errorf("WithContext(\"none\") = %q, want resolv.conf's", r.Servers())
	}
}

// FromContext reuses what it read in resolv.conf for systemTTL.
func TestFromContext_CachesSystem(t *testing.T) {
	setResolvConf(t, "nameserver 192.0.2.1\n")
	if r := FromContext(context.Background()); r.Server() != "192.0.2.1:53" {
		t.Fatalf("FromContext = %q", r.Servers())
	}
	if err := os.WriteFile(resolvConfPath, []byte("nameserver 192.0.2.2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := FromContext(context.Background()); r.Server() != "192.0.2.1:53" {
		t.Errorf("FromContext read resolv.conf again within systemTTL: %q", r.Servers())
	}

	system.Lock()
	system.at = time.Now().Add(-systemTTL)
	system.Unlock()
	if r := FromContext(context.Background()); r.Server() != "192.0.2.2:53" {
		t.Errorf("FromContext did not read resolv.conf again after systemTTL: %q", r.Servers())
	}
}

func TestWithContext_CopiesServers(t *testing.T) {
	servers := []string{"192.0.2.53:53"}
	ctx := WithContext(context.Background(), servers)
	servers[0] = "203.0.113.1:53"
	r := FromContext(ctx)
	if r.Server() != "192.0.2.53:53" {
		t.Errorf("WithContext kept a reference to the caller's slice: %q", r.Servers())
	}
	r.Servers()[0] = "203.0.113.1:53"
	if r.Server() != "192.0.2.53:53" {
		t.Error("Servers() returned the resolver's own slice")
	}
}

func TestWithOption(t *testing.T) {
	base := FromContext(WithContext(context.Background(), []string{"192.0.2.53:53"}))
	opts := checker.CheckerOptions{"resolver": "9.9.9.9, 149.112.112.112"}

	r, err := base.WithOption(context.Background(), opts, "resolver")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.Servers(), []string{"9.9.9.9:53", "149.112.112.112:53"}) {
		t.Errorf("WithOption servers = %q", r.Servers())
	}
	if r.Trusted() {
		t.Error("a resolver option the host did not certify is trusted")
	}

	r, err = base.WithOption(checker.WithAdminOptions(context.Background(), "resolver"), opts, "resolver")
	if err != nil {
		t.Fatal(err)
	}
	if !r.Trusted() {
		t.Error("a resolver option the host certified is not trusted")
	}

	for _, value := range []any{nil, "", "  ", "none"} {
		o := checker.CheckerOptions{}
		if value != nil {
			o["resolver"] = value
		}
		r, err := base.WithOption(context.Background(), o, "resolver")
		if err != nil || r != base {
			t.Errorf("WithOption(%v) = %v, %v; want the resolver unchanged", value, r, err)
		}
	}

	if _, err := base.WithOption(context.Background(), checker.CheckerOptions{"resolver": "dns.example.com"}, "resolver"); err == nil {
		t.Error("WithOption accepted a host name")
	}

	for _, value := range []any{[]string{"9.9.9.9", "149.112.112.112"}, []any{"9.9.9.9", "149.112.112.112"}} {
		r, err := base.WithOption(context.Background(), checker.CheckerOptions{"resolver": value}, "resolver")
		if err != nil {
			t.Errorf("WithOption(%#v): %v", value, err)
			continue
		}
		if !slices.Equal(r.Servers(), []string{"9.9.9.9:53", "149.112.112.112:53"}) {
			t.Errorf("WithOption(%#v) servers = %q", value, r.Servers())
		}
	}

	for _, value := range []any{42, true, map[string]any{"a": "9.9.9.9"}, []any{"9.9.9.9", 1}} {
		if _, err := base.WithOption(context.Background(), checker.CheckerOptions{"resolver": value}, "resolver"); err == nil {
			t.Errorf("WithOption(%#v): want an error, not the default resolver", value)
		}
	}
}

func TestIsLocal(t *testing.T) {
	tests := []struct {
		servers []string
		want    bool
	}{
		{nil, false},
		{[]string{"127.0.0.1:53"}, true},
		{[]string{"127.0.0.53:53", "[::1]:53"}, true},
		{[]string{"127.0.0.1:53", "192.0.2.1:53"}, false},
		{[]string{"1.1.1.1:53"}, false},
	}
	for _, tt := range tests {
		if got := (&Resolver{servers: tt.servers}).IsLocal(); got != tt.want {
			t.Errorf("IsLocal(%q) = %v, want %v", tt.servers, got, tt.want)
		}
	}
}

func query(name string) *dns.Msg {
	m := new(dns.Msg)
	m.SetQuestion(name, dns.TypeA)
	m.RecursionDesired = false
	return m
}

func TestExchange(t *testing.T) {
	var rd atomic.Bool
	addr := startDNS(t, answerA("192.0.2.10", &rd))
	r := FromContext(WithContext(context.Background(), []string{addr}))

	m := query("www.example.com.")
	resp, server, err := r.Exchange(context.Background(), m, testTimeout)
	if err != nil {
		t.Fatal(err)
	}
	if server != addr || len(resp.Answer) != 1 {
		t.Errorf("Exchange = %v from %s, want one answer from %s", resp.Answer, server, addr)
	}
	if !rd.Load() {
		t.Error("Exchange sent the query without RD")
	}
	if m.RecursionDesired {
		t.Error("Exchange changed the caller's message")
	}
}

// A resolver the administrator did not choose goes through the guard, which
// refuses loopback by default.
func TestExchange_UntrustedIsGuarded(t *testing.T) {
	addr := startDNS(t, answerA("192.0.2.10", nil))
	r, err := FromContext(context.Background()).WithOption(context.Background(), checker.CheckerOptions{"resolver": addr}, "resolver")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Exchange(context.Background(), query("www.example.com."), testTimeout); !errors.Is(err, netguard.ErrBlocked) {
		t.Errorf("Exchange to an untrusted loopback resolver: err = %v, want netguard.ErrBlocked", err)
	}
}

func TestExchange_TriesNextServer(t *testing.T) {
	addr := startDNS(t, answerA("192.0.2.10", nil))
	silent := silentAddr(t)
	r := FromContext(WithContext(context.Background(), []string{silent, addr}))

	_, server, err := r.Exchange(context.Background(), query("www.example.com."), 300*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if server != addr {
		t.Errorf("Exchange answered from %s, want %s", server, addr)
	}

	r = FromContext(WithContext(context.Background(), []string{silent}))
	if _, _, err := r.Exchange(context.Background(), query("www.example.com."), 300*time.Millisecond); err == nil {
		t.Error("Exchange with no resolver answering: want an error")
	}
}

// answerRcode answers every query with rcode and no record, and counts them.
func answerRcode(rcode int, count *atomic.Int32) dns.HandlerFunc {
	return func(w dns.ResponseWriter, req *dns.Msg) {
		if count != nil {
			count.Add(1)
		}
		m := new(dns.Msg)
		m.SetRcode(req, rcode)
		w.WriteMsg(m)
	}
}

func TestExchange_MovesOnFromServerFailure(t *testing.T) {
	full := startDNS(t, answerA("192.0.2.10", nil))
	for _, rcode := range []int{dns.RcodeServerFailure, dns.RcodeRefused, dns.RcodeNotImplemented} {
		failing := startDNS(t, answerRcode(rcode, nil))
		r := FromContext(WithContext(context.Background(), []string{failing, full}))
		resp, server, err := r.Exchange(context.Background(), query("www.example.com."), testTimeout)
		if err != nil {
			t.Fatal(err)
		}
		if server != full || resp.Rcode != dns.RcodeSuccess || len(resp.Answer) != 1 {
			t.Errorf("%s first: Exchange = %v from %s, want the answer of %s", dns.RcodeToString[rcode], resp, server, full)
		}
	}
}

// An Rcode that speaks for the name ends the walk: the next resolver is not
// asked.
func TestExchange_StopsOnAnswerForTheName(t *testing.T) {
	for _, rcode := range []int{dns.RcodeSuccess, dns.RcodeNameError, dns.RcodeFormatError} {
		var asked atomic.Int32
		first := startDNS(t, answerRcode(rcode, nil))
		second := startDNS(t, answerRcode(dns.RcodeSuccess, &asked))
		r := FromContext(WithContext(context.Background(), []string{first, second}))
		resp, server, err := r.Exchange(context.Background(), query("www.example.com."), testTimeout)
		if err != nil {
			t.Fatal(err)
		}
		if server != first || resp.Rcode != rcode {
			t.Errorf("%s first: Exchange = %s from %s, want it from %s", dns.RcodeToString[rcode], dns.RcodeToString[resp.Rcode], server, first)
		}
		if asked.Load() != 0 {
			t.Errorf("%s first: Exchange asked the next resolver", dns.RcodeToString[rcode])
		}
	}
}

// When no resolver gives a better answer, the first SERVFAIL is returned
// rather than an error, so that a checker sees a bogus zone for what it is;
// an answer beats a resolver that does not answer.
func TestExchange_KeepsServerFailureWhenNoneAnswers(t *testing.T) {
	var asked atomic.Int32
	servfail := startDNS(t, answerRcode(dns.RcodeServerFailure, &asked))
	refused := startDNS(t, answerRcode(dns.RcodeRefused, &asked))
	silent := silentAddr(t)
	r := FromContext(WithContext(context.Background(), []string{silent, servfail, refused}))
	resp, server, err := r.Exchange(context.Background(), query("www.example.com."), 300*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if server != servfail || resp.Rcode != dns.RcodeServerFailure {
		t.Errorf("Exchange = %s from %s, want SERVFAIL from %s", dns.RcodeToString[resp.Rcode], server, servfail)
	}
	if asked.Load() != 2 {
		t.Errorf("Exchange asked %d failing resolvers, want 2", asked.Load())
	}
}

// A truncated answer whose TCP retry failed still beats a SERVFAIL: it may
// carry the answer, in part.
func TestExchange_PrefersTruncatedToServerFailure(t *testing.T) {
	truncated := startUDPOnly(t, func(w dns.ResponseWriter, req *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(req)
		m.Truncated = true
		w.WriteMsg(m)
	})
	servfail := startDNS(t, answerRcode(dns.RcodeServerFailure, nil))
	r := FromContext(WithContext(context.Background(), []string{servfail, truncated}))
	resp, server, err := r.Exchange(context.Background(), query("www.example.com."), 300*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if server != truncated || !resp.Truncated {
		t.Errorf("Exchange = %v from %s, want the truncated answer of %s", resp, server, truncated)
	}
}

func TestRetryRcode(t *testing.T) {
	for rcode, want := range map[int]bool{
		dns.RcodeSuccess:        false,
		dns.RcodeNameError:      false,
		dns.RcodeFormatError:    false,
		dns.RcodeServerFailure:  true,
		dns.RcodeRefused:        true,
		dns.RcodeNotImplemented: true,
	} {
		if got := RetryRcode(rcode); got != want {
			t.Errorf("RetryRcode(%s) = %v, want %v", dns.RcodeToString[rcode], got, want)
		}
	}
}

func TestExchange_RetriesTruncatedOverTCP(t *testing.T) {
	addr := startDNS(t, func(w dns.ResponseWriter, req *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(req)
		if w.RemoteAddr().Network() == "udp" {
			m.Truncated = true
		} else {
			m.Answer = []dns.RR{&dns.A{
				Hdr: dns.RR_Header{Name: req.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
				A:   net.ParseIP("192.0.2.10"),
			}}
		}
		w.WriteMsg(m)
	})
	r := FromContext(WithContext(context.Background(), []string{addr}))
	resp, _, err := r.Exchange(context.Background(), query("www.example.com."), testTimeout)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Truncated || len(resp.Answer) != 1 {
		t.Errorf("Exchange kept the truncated UDP answer: %v", resp)
	}
}

// When TCP fails, the truncated UDP answer is returned rather than an error,
// once no other resolver gives a full one.
func TestExchange_KeepsTruncatedWhenTCPFails(t *testing.T) {
	addr := startUDPOnly(t, func(w dns.ResponseWriter, req *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(req)
		m.Truncated = true
		w.WriteMsg(m)
	})
	silent := silentAddr(t)
	r := FromContext(WithContext(context.Background(), []string{addr, silent}))
	resp, server, err := r.Exchange(context.Background(), query("www.example.com."), 300*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if server != addr || !resp.Truncated {
		t.Errorf("Exchange = %v from %s, want the truncated answer of %s", resp, server, addr)
	}

	full := startDNS(t, answerA("192.0.2.10", nil))
	r = FromContext(WithContext(context.Background(), []string{addr, full}))
	resp, server, err = r.Exchange(context.Background(), query("www.example.com."), 300*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if server != full || resp.Truncated {
		t.Errorf("Exchange = %v from %s, want the full answer of %s", resp, server, full)
	}
}

func TestExchange_StopsWhenContextIsDone(t *testing.T) {
	var queried atomic.Bool
	addr := startDNS(t, func(w dns.ResponseWriter, req *dns.Msg) {
		queried.Store(true)
		answerA("192.0.2.10", nil)(w, req)
	})
	r := FromContext(WithContext(context.Background(), []string{addr}))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := r.Exchange(ctx, query("www.example.com."), testTimeout); !errors.Is(err, context.Canceled) {
		t.Errorf("Exchange on a canceled context: err = %v, want context.Canceled", err)
	}
	if queried.Load() {
		t.Error("Exchange sent a query once the context was done")
	}

	if _, _, err := (&Resolver{}).Exchange(context.Background(), query("www.example.com."), testTimeout); err == nil {
		t.Error("Exchange without any resolver: want an error")
	}
}

func TestNetResolver(t *testing.T) {
	addr := startDNS(t, answerA("192.0.2.10", nil))
	r := FromContext(WithContext(context.Background(), []string{addr}))

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	addrs, err := r.NetResolver(ctx, testTimeout).LookupIPAddr(ctx, "www.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(addrs) != 1 || addrs[0].IP.String() != "192.0.2.10" {
		t.Errorf("LookupIPAddr = %v, want 192.0.2.10 from the configured resolver", addrs)
	}
}
