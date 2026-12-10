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
	"log"
	"strings"

	"git.happydns.org/checker-sdk-go/checker/resolver"
)

// Same names as happyDomain's own setting, so one line in a deployment
// configures the server and every checker alike.
const (
	resolverEnv  = "HAPPYDOMAIN_DEFAULT_RESOLVER"
	resolverFlag = "default-resolver"
)

// defaultResolver is registered on the default flag set, like -healthcheck,
// so that every checker main gets it from its flag.Parse().
var defaultResolver resolverList

func init() {
	flag.Var(&defaultResolver, resolverFlag,
		"recursive resolver IP[:port], tried in order (repeatable, comma separated; "+
			"adds to "+resolverEnv+"; \"none\" clears it); default: /etc/resolv.conf")
}

// resolverList is the flag.Value behind -default-resolver. It keeps values
// unparsed: the environment, which comes first, is only read when the server
// is built.
type resolverList struct {
	values []string
}

func (l *resolverList) String() string {
	if l == nil {
		return ""
	}
	return strings.Join(l.values, ",")
}

// Set validates each entry right away, so that a typo is reported by
// flag.Parse with the usage, as happyDomain does, rather than later.
func (l *resolverList) Set(value string) error {
	if _, err := resolver.Parse(value); err != nil {
		return err
	}
	l.values = append(l.values, value)
	return nil
}

// defaultResolvers returns the resolvers of a standalone checker. As in
// happyDomain, the environment comes first and the flags add to it, in the
// order given. When none is set, those of /etc/resolv.conf are read once
// here, then resolver.Fallback.
func defaultResolvers(flagValues []string, envValue string) ([]string, error) {
	servers, err := resolver.Parse(append([]string{envValue}, flagValues...)...)
	if err != nil {
		return nil, err
	}
	if len(servers) > 0 {
		return servers, nil
	}
	servers, err = resolver.System()
	if err != nil {
		log.Printf("no -%s given, and %v; sending recursive queries to %s", resolverFlag, err, resolver.Fallback)
		return []string{resolver.Fallback}, nil
	}
	return servers, nil
}
