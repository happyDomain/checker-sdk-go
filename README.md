# checker-sdk-go

Public Go SDK for writing [happyDomain](https://happydomain.org) checker plugins.

This module provides the stable types, helpers, and HTTP server scaffolding
that all checker plugins need, independent of the happyDomain server itself.

## Why a separate module?

The happyDomain server is licensed under AGPL-3.0 (with a commercial option).
If checkers had to import the server's internal packages, every checker, even
trivial ones, would inherit those licensing constraints.

This SDK is released under the **Apache License 2.0**, so:

- You can write a checker plugin under any license you want (MIT, Apache,
  proprietary, AGPL, whatever fits your needs).
- A plugin built against this SDK is *not* a derivative work of happyDomain.
- happyDomain itself depends on this SDK (as an Apache-licensed dependency,
  which is compatible with AGPL).

## Installation

```bash
go get git.happydns.org/checker-sdk-go/checker
```

## Getting started

See [checker-dummy](https://git.happydns.org/checker-dummy) for a
fully working, documented template.

## Extending the server

`checker.Server` exposes the standard SDK routes (`/health`, `/collect`,
and, depending on the provider's optional interfaces, `/definition`,
`/evaluate`, `/report`). Plugins that need to serve auxiliary endpoints
(debug pages, webhooks, custom UI assets, …) can register them on the
same mux:

```go
srv := checker.NewServer(provider)

srv.HandleFunc("GET /debug/state", func(w http.ResponseWriter, r *http.Request) {
    // …
})

// Opt a custom route into the in-flight / load-average signal
// reported on /health:
srv.Handle("POST /webhook", srv.TrackWork(myWebhookHandler))

log.Fatal(srv.ListenAndServe(":8080"))
```

Patterns that collide with built-in routes panic at registration:
pick non-overlapping paths. Custom handlers are not wrapped by the
load-tracking middleware unless you opt in via `TrackWork`.

## Standalone human UI (`/check`)

Providers that implement `CheckerInteractive` get a built-in human-facing
web form on `/check`, usable outside of happyDomain:

```go
type CheckerInteractive interface {
    RenderForm() []CheckerOptionField
    ParseForm(r *http.Request) (CheckerOptions, error)
}
```

- `GET /check` renders a form derived from `RenderForm()`.
- `POST /check` calls `ParseForm` to obtain `CheckerOptions`, runs the
  standard `Collect` → `Evaluate` → `GetHTMLReport` / `ExtractMetrics`
  pipeline, and returns a consolidated HTML page.

`ParseForm` is where the checker replaces what happyDomain would normally
auto-fill (zone records, service payload, …), typically by issuing its
own DNS queries from the human-supplied inputs.

## Outbound connections

A check connects to whatever the zone or the user points it at. To keep it
from reaching services behind the firewall, dial through the guard the
context carries:

```go
dialer := checker.GuardFromContext(ctx).Dialer(10 * time.Second)
conn, err := dialer.DialContext(ctx, "tcp", target)
```

Without a guard in the context, `GuardFromContext` returns nil, which applies
the default policy: public addresses only. The guard is a
`git.happydns.org/netguard` `*Guard`, which also provides URL checks; its
`guardhttp` subpackage provides an HTTP client.

Guard every target, whatever option it comes from: admin options included.
An admin option may be overridden by a user, and on a standalone checker
`/collect` and `/check` take every option from whoever sends the request.

The one exception is an admin option whose value happyDomain certifies as the
one its administrator set, for a checker it loads as a plugin or builds in:

```go
client := guardhttp.Client(checker.GuardFromContext(ctx), 30*time.Second)
if checker.IsAdminOption(ctx, "apiURL") {
	client = &http.Client{Timeout: 30 * time.Second}
}
```

A standalone checker never sees an option certified that way.

To allow internal targets, such as a self-hosted API set in an admin option,
list them, separated by commas, in `-outbound-allowed-target` or in the
`HAPPYDOMAIN_OUTBOUND_ALLOWED_TARGET` environment variable:

```bash
HAPPYDOMAIN_OUTBOUND_ALLOWED_TARGET=10.0.0.53,192.168.1.0/24 ./checker-foo
```

Built as a happyDomain plugin, a checker follows happyDomain's own
`-outbound-allowed-target` list.

## Recursive resolver

A check that needs a recursive resolver, to find a zone's name servers or
the addresses of a host, asks the one the context carries, through the
`checker/resolver` package. Only that package links `github.com/miekg/dns`.

```go
r := resolver.FromContext(ctx)

m := new(dns.Msg)
m.SetQuestion("example.com.", dns.TypeSOA)
resp, server, err := r.Exchange(ctx, m, 5*time.Second)

// Or, for the standard library's lookups:
nss, err := r.NetResolver(ctx, 5*time.Second).LookupNS(ctx, "example.com")
```

`Exchange` sets RD, tries each resolver in turn, and asks again over TCP
when the answer is truncated. Like a stub resolver, it moves on to the next
resolver on SERVFAIL, REFUSED or NOTIMP; when every resolver answers so, it
returns the first of those answers rather than an error, so that a checker
still sees the SERVFAIL of a validating resolver on a bogus zone. Every other
setting (EDNS0, DO, CD) is up to the caller, on the message.

The resolvers come from the host: `-default-resolver` or the
`HAPPYDOMAIN_DEFAULT_RESOLVER` environment variable for a standalone checker,
the ones a host passes with `resolver.WithContext` for a plugin. Both take IP
addresses, port 53 by default, separated by commas. `WithContext` cannot
report an invalid entry, which only fails when dialed: a host should check
its setting with `resolver.Parse` when it starts. When none is set, the
resolvers of `/etc/resolv.conf` are used (read again at most every 30
seconds), and failing that `resolver.Fallback` (1.1.1.1).

```bash
HAPPYDOMAIN_DEFAULT_RESOLVER=127.0.0.53 ./checker-foo
```

The administrator chose those resolvers: they are reached without the guard,
since they often listen on loopback. A checker that lets an option name its
own resolver goes through `WithOption`, which applies the guard unless
happyDomain certifies the option as an admin one:

```go
r, err := resolver.FromContext(ctx).WithOption(ctx, opts, "resolver")
```

A checker that trusts the AD bit should check `r.IsLocal()` first: from a
remote resolver, that bit travels unauthenticated.

## License

Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).
