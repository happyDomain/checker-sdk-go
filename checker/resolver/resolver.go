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

// Package resolver gives a checker the recursive resolver it sends its RD=1
// queries to.
//
// As with the outbound guard, the host chooses it: happyDomain for a checker
// it loads as a plugin or builds in, the SDK server for a standalone checker,
// from -default-resolver or HAPPYDOMAIN_DEFAULT_RESOLVER. A checker only reads
// it, with FromContext.
//
// It lives apart from the checker package so that a checker which sends no
// DNS query does not link github.com/miekg/dns.
package resolver

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"git.happydns.org/checker-sdk-go/checker"
	"github.com/miekg/dns"
)

// Fallback is the resolver used when neither the host nor /etc/resolv.conf
// provides one, as in a scratch container. It sends the queries to
// Cloudflare: operators that care should mount a resolv.conf or set
// -default-resolver.
var Fallback = "1.1.1.1:53"

// resolvConfPath is a variable so that tests can point it elsewhere.
var resolvConfPath = "/etc/resolv.conf"

var fallbackWarning sync.Once

// systemTTL is how long FromContext reuses what it read in /etc/resolv.conf,
// so that a check sending many queries does not read the file for each one,
// while a resolv.conf rewritten by DHCP is still picked up.
const systemTTL = 30 * time.Second

var system struct {
	sync.Mutex
	path    string
	at      time.Time
	servers []string
	err     error
}

// Resolver is a list of recursive resolvers, to try in turn.
type Resolver struct {
	servers []string
	// trusted is set when the administrator chose the servers: they are
	// reached without the guard, as they often listen on loopback.
	trusted bool
}

// Parse turns entries into the "ip:port" to dial, port 53 by default, as
// happyDomain's -default-resolver does. Each value may hold several entries
// separated by commas; "none" drops every entry before it. A host name is
// refused: resolving it would need the very resolver being configured.
func Parse(values ...string) ([]string, error) {
	return parse(values, true)
}

// parse is Parse; when strict is false, an entry it cannot read is kept as
// is, so that dialing it reports the error.
func parse(values []string, strict bool) ([]string, error) {
	servers := []string{}
	for _, value := range values {
		for item := range strings.SplitSeq(value, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			if strings.EqualFold(item, "none") {
				servers = []string{}
				continue
			}
			server, err := canonical(item)
			if err != nil {
				if strict {
					return nil, err
				}
				server = item
			}
			servers = append(servers, server)
		}
	}
	return servers, nil
}

func canonical(item string) (string, error) {
	if addrPort, err := netip.ParseAddrPort(item); err == nil {
		if addrPort.Port() == 0 {
			return "", fmt.Errorf("resolver %q: port 0 cannot be dialed", item)
		}
		return addrPort.String(), nil
	}
	host := item
	bracketed := strings.HasPrefix(item, "[") && strings.HasSuffix(item, "]")
	if bracketed {
		host = item[1 : len(item)-1]
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || (bracketed && !addr.Is6()) {
		return "", fmt.Errorf("resolver %q is not an IP address, with an optional port", item)
	}
	return netip.AddrPortFrom(addr, 53).String(), nil
}

// System returns the "ip:port" of every resolver of /etc/resolv.conf, in the
// order set there.
func System() ([]string, error) {
	cfg, err := dns.ClientConfigFromFile(resolvConfPath)
	if err != nil {
		return nil, fmt.Errorf("unable to read the system resolvers: %w", err)
	}
	if len(cfg.Servers) == 0 {
		return nil, errors.New("no resolver in " + resolvConfPath)
	}
	servers := make([]string, len(cfg.Servers))
	for i, server := range cfg.Servers {
		servers[i] = net.JoinHostPort(server, cfg.Port)
	}
	return servers, nil
}

// systemCached returns System, read again only once systemTTL has passed or
// resolvConfPath has changed.
func systemCached() ([]string, error) {
	system.Lock()
	defer system.Unlock()
	if system.path != resolvConfPath || time.Since(system.at) >= systemTTL {
		system.servers, system.err = System()
		system.path, system.at = resolvConfPath, time.Now()
	}
	return system.servers, system.err
}

type ctxKey struct{}

// WithContext returns a context carrying the resolvers the host was
// configured with. They are the administrator's: a checker reaches them
// without the guard. An empty list leaves FromContext to the system resolvers.
//
// Entries are read as Parse does: an IP address, port 53 by default, several
// of them possibly separated by commas, "none" dropping those before it. An
// entry Parse refuses is kept as is, and fails when dialed: a host should
// validate its setting with Parse when it starts.
func WithContext(ctx context.Context, servers []string) context.Context {
	parsed, _ := parse(servers, false)
	return context.WithValue(ctx, ctxKey{}, parsed)
}

// FromContext returns the resolvers set by WithContext, or else those of
// /etc/resolv.conf, read at most every systemTTL, or else Fallback. It never
// returns nil.
func FromContext(ctx context.Context) *Resolver {
	if servers, _ := ctx.Value(ctxKey{}).([]string); len(servers) > 0 {
		return &Resolver{servers: servers, trusted: true}
	}
	if servers, err := systemCached(); err == nil {
		return &Resolver{servers: servers, trusted: true}
	} else {
		fallbackWarning.Do(func() {
			log.Printf("resolver: %v; sending recursive queries to %s", err, Fallback)
		})
	}
	return &Resolver{servers: []string{Fallback}, trusted: true}
}

// WithOption returns the resolvers option id names, when it is set, in place
// of r's. They are reached without the guard only if the host certifies, with
// checker.IsAdminOption, that the administrator chose them: a value a user
// set, or one a standalone checker received in a request, goes through it.
//
// The option is a string or a list of strings, read as Parse does; any other
// value is an error. An unset or empty option, or one reading "none",
// returns r.
func (r *Resolver) WithOption(ctx context.Context, opts checker.CheckerOptions, id string) (*Resolver, error) {
	values, err := optionValues(opts, id)
	if err != nil {
		return nil, err
	}
	servers, err := Parse(values...)
	if err != nil {
		return nil, fmt.Errorf("option %q: %w", id, err)
	}
	if len(servers) == 0 {
		return r, nil
	}
	return &Resolver{servers: servers, trusted: checker.IsAdminOption(ctx, id)}, nil
}

func optionValues(opts checker.CheckerOptions, id string) ([]string, error) {
	if raw, ok := opts[id]; !ok || raw == nil {
		return nil, nil
	}
	if value, ok := checker.GetOption[string](opts, id); ok {
		return []string{value}, nil
	}
	if values, ok := checker.GetOption[[]string](opts, id); ok {
		return values, nil
	}
	return nil, fmt.Errorf("option %q: want a string or a list of strings, got %T", id, opts[id])
}

// Servers returns the "ip:port" of the resolvers, in the order to try them.
func (r *Resolver) Servers() []string {
	return append([]string(nil), r.servers...)
}

// Server returns the first resolver, or "" when there is none.
func (r *Resolver) Server() string {
	if len(r.servers) == 0 {
		return ""
	}
	return r.servers[0]
}

// Trusted reports whether the administrator chose the resolvers, so that
// they are reached without the guard.
func (r *Resolver) Trusted() bool {
	return r.trusted
}

// IsLocal reports whether every resolver listens on loopback. Only then can
// a checker trust the AD bit of their answers: from a remote resolver, it
// travels unauthenticated and can be forged on path.
func (r *Resolver) IsLocal() bool {
	if len(r.servers) == 0 {
		return false
	}
	for _, server := range r.servers {
		addrPort, err := netip.ParseAddrPort(server)
		if err != nil || !addrPort.Addr().IsLoopback() {
			return false
		}
	}
	return true
}

// Dialer returns the dialer that reaches the resolvers: a plain one when they
// are trusted, the guard of ctx otherwise.
func (r *Resolver) Dialer(ctx context.Context, timeout time.Duration) *net.Dialer {
	if r.trusted {
		return &net.Dialer{Timeout: timeout}
	}
	return checker.GuardFromContext(ctx).Dialer(timeout)
}

// Exchange sends m, with RD set, to each resolver in turn, as a stub resolver
// does; a truncated answer is asked again over TCP. It returns the first
// answer that speaks for the name, and the resolver that gave it.
//
// An answer whose Rcode speaks for the resolver rather than for the name
// (SERVFAIL, REFUSED, NOTIMP: see RetryRcode) moves on to the next resolver.
// When none gives a better one, Exchange returns, rather than an error, the
// first truncated answer whose TCP retry failed, TC set, or else the first of
// those answers: a validating resolver's SERVFAIL on a bogus zone still
// reaches the caller. m itself is left as is.
//
// Every other setting is the caller's to make on m: EDNS0, DO, or CD, which
// keeps a validating resolver from answering SERVFAIL on a bogus zone.
func (r *Resolver) Exchange(ctx context.Context, m *dns.Msg, timeout time.Duration) (*dns.Msg, string, error) {
	if len(r.servers) == 0 {
		return nil, "", errors.New("no resolver configured")
	}
	q := m.Copy()
	q.RecursionDesired = true
	if q.Id == 0 {
		q.Id = dns.Id()
	}

	dialer := r.Dialer(ctx, timeout)
	udp := dns.Client{Timeout: timeout, Dialer: dialer}
	tcp := dns.Client{Net: "tcp", Timeout: timeout, Dialer: dialer}

	var errs []error
	var truncated, failed *dns.Msg
	var truncatedFrom, failedFrom string
	for _, server := range r.servers {
		// ExchangeContext only honors ctx's deadline, not its cancellation.
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		resp, _, err := udp.ExchangeContext(ctx, q, server)
		if err == nil && resp != nil && resp.Truncated {
			if err := ctx.Err(); err != nil {
				return nil, "", err
			}
			full, _, tcpErr := tcp.ExchangeContext(ctx, q, server)
			if tcpErr == nil && full == nil {
				tcpErr = errors.New("empty response")
			}
			if tcpErr != nil {
				if truncated == nil {
					truncated, truncatedFrom = resp, server
				}
				errs = append(errs, fmt.Errorf("%s over TCP: %w", server, tcpErr))
				continue
			}
			resp = full
		}
		if err == nil && resp == nil {
			err = errors.New("empty response")
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", server, err))
			continue
		}
		if RetryRcode(resp.Rcode) {
			if failed == nil {
				failed, failedFrom = resp, server
			}
			continue
		}
		return resp, server, nil
	}
	if truncated != nil {
		return truncated, truncatedFrom, nil
	}
	if failed != nil {
		return failed, failedFrom, nil
	}
	return nil, "", fmt.Errorf("no resolver answered: %w", errors.Join(errs...))
}

// RetryRcode reports whether an answer with this Rcode speaks for the
// resolver that gave it rather than for the name asked, so that Exchange
// asks the next resolver: SERVFAIL, REFUSED and NOTIMP, as glibc and Go's
// own resolver do. FORMERR is not one: it most often comes from the query
// itself, such as its EDNS0, which another resolver would refuse as well.
func RetryRcode(rcode int) bool {
	switch rcode {
	case dns.RcodeServerFailure, dns.RcodeRefused, dns.RcodeNotImplemented:
		return true
	}
	return false
}

// NetResolver returns a *net.Resolver asking these resolvers, for the
// LookupNS or LookupHost of a checker. Each connection it opens goes to the
// next resolver, so that Go's retries move from one to the other.
func (r *Resolver) NetResolver(ctx context.Context, timeout time.Duration) *net.Resolver {
	dialer := r.Dialer(ctx, timeout)
	servers := r.Servers()
	var next atomic.Uint32
	return &net.Resolver{
		PreferGo: true,
		Dial: func(dctx context.Context, network, _ string) (net.Conn, error) {
			if len(servers) == 0 {
				return nil, errors.New("no resolver configured")
			}
			server := servers[int((next.Add(1)-1)%uint32(len(servers)))]
			return dialer.DialContext(dctx, network, server)
		},
	}
}
