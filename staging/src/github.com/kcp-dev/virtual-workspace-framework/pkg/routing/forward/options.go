/*
Copyright 2026 The kcp Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package forward

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
)

// Options is shared configuration options between all forwards.
type Options struct {
	// Target returns the URL a request is forwarded to.
	// It has to be an https URL with a host and an absolute path.
	Target func(req *http.Request) (*url.URL, error)

	// Transport reaches the backend.
	Transport http.RoundTripper

	// AllowedHeaders names the request headers that are forwarded.
	// Every other request header is dropped. See SafeAllowedHeaders.
	// A header a backend could take an identity from cannot be allowed.
	AllowedHeaders []string

	// AllowRedirects relays redirects of the backend to the client, which may present its own credentials at their destination.
	// Set it only for a backend that is trusted with them.
	// Redirects are answered with an error otherwise.
	AllowRedirects bool

	// ErrorHandler and ErrorLog are those of httputil.ReverseProxy.
	ErrorHandler func(http.ResponseWriter, *http.Request, error)
	ErrorLog     *log.Logger
}

// validate validates Options.
// reservedHeaders are headers that may not be specified in AllowedHeaders.
func (o *Options) validate(reservedHeaders ...string) error {
	if o.Target == nil {
		return errors.New("invalid forwarder options: a target is required")
	}
	if o.Transport == nil {
		return errors.New("invalid forwarder options: a transport is required")
	}

	allowed, err := validateAllowedHeaders(o.AllowedHeaders, reservedHeaders)
	if err != nil {
		return fmt.Errorf("invalid forwarder options: %w", err)
	}
	o.AllowedHeaders = allowed

	return nil
}

func (o Options) target(req *http.Request) (*url.URL, error) {
	target, err := o.Target(req)
	if err != nil {
		return nil, fmt.Errorf("getting the target: %w", err)
	}
	if target == nil {
		return nil, errors.New("no target")
	}
	if target.Scheme != "https" {
		return nil, fmt.Errorf("the target %q is not an https URL", target)
	}
	if target.Host == "" {
		return nil, fmt.Errorf("the target %q forwards from a kcp component to itself (missing host)", target)
	}
	if !strings.HasPrefix(target.Path, "/") {
		return nil, fmt.Errorf("the target %q has no absolute path", target)
	}

	// Prevent query parameter smuggling by encoding the query when go
	// fails to parse the query.
	// Go does not consider `;` as a separator in lieu for `&` but other
	// backends accept this - so a client could smuggle additional parameters
	// by using `;`.
	// A practical exploit would only be possible if the forwarder
	// itself or something behind it authorizes the request without
	// further sanitization and a different backend acts on the smuggled
	// parameters that were not part of the authorization check.
	//
	// `.ParseQuery` errors if the query contains `;` as separator, then
	// `.Encode` drops pairs containing `;` and builds a new query only
	// using `&` as separator.
	if _, err := url.ParseQuery(target.RawQuery); err != nil {
		cleaned := *target
		cleaned.RawQuery = cleaned.Query().Encode()
		target = &cleaned
	}

	return target, nil
}
