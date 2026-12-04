/*
Copyright 2026 The Radius Authors.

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

package mtls

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"

	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

type servingConnectionKey struct{}

func (s *Source) retireServingGenerations(current *material) {
	if s.kind == servingPairOnly {
		// Without local trust anchors, a replaced pair proves nothing against the old
		// handshake. Keep its entry so the request guard can drain the connection while
		// the old material is still valid. ConnState removes the entry when it closes.
		return
	}
	s.serving.Range(func(key, value any) bool {
		handshake := value.(*material)
		if !s.acceptsHandshake(handshake, current) {
			s.serving.Delete(key)
		}
		return true
	})
}

func (s *Source) acceptsHandshake(handshake, current *material) bool {
	if s.kind == servingPairOnly {
		// No local trust anchors: only the generation actually presented is current.
		return handshake == current
	}
	_, err := handshake.cert.Leaf.Verify(x509.VerifyOptions{Roots: current.pool,
		Intermediates: handshake.intermediates, CurrentTime: s.now(),
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	return err == nil
}

// GuardServingGeneration checks the actual handshake's own chain on every request,
// including pooled HTTP/1.1 and HTTP/2. Install before starting the server.
func (s *Source) GuardServingGeneration(server *http.Server) {
	s.guardServing.Store(true)
	priorContext, priorState := server.ConnContext, server.ConnState
	server.ConnContext = func(ctx context.Context, conn net.Conn) context.Context {
		if priorContext != nil {
			ctx = priorContext(ctx, conn)
		}
		if conn, ok := conn.(*tls.Conn); ok {
			return context.WithValue(ctx, servingConnectionKey{}, conn.NetConn())
		}
		return ctx
	}
	server.ConnState = func(conn net.Conn, state http.ConnState) {
		if state == http.StateClosed || state == http.StateHijacked {
			if conn, ok := conn.(*tls.Conn); ok {
				s.serving.Delete(conn.NetConn())
			}
		}
		if priorState != nil {
			priorState(conn, state)
		}
	}
	next := server.Handler
	if next == nil {
		next = http.DefaultServeMux
	}
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil {
			next.ServeHTTP(w, r)
			return
		}
		current, err := s.load()
		if err != nil {
			s.serving.Delete(r.Context().Value(servingConnectionKey{}))
			ucplog.FromContextOrDiscard(r.Context()).Error(err, "Serving trust unavailable")
			w.Header().Set("Connection", "close")
			http.Error(w, "TLS serving generation unavailable", http.StatusServiceUnavailable)
			return
		}
		value, ok := s.serving.Load(r.Context().Value(servingConnectionKey{}))
		if !ok {
			// Retired connections cannot recover. net/http closes HTTP/1.1
			// after the response and sends GOAWAY on HTTP/2.
			w.Header().Set("Connection", "close")
			http.Error(w, "TLS handshake generation unavailable", http.StatusServiceUnavailable)
			return
		}
		handshake := value.(*material)
		if handshake.epoch != current.epoch {
			w.Header().Set("Connection", "close")
			http.Error(w, "TLS serving generation invalidated", http.StatusServiceUnavailable)
			return
		}
		if err := s.checkMaterial(handshake); err != nil {
			w.Header().Set("Connection", "close")
			http.Error(w, "TLS serving generation expired", http.StatusServiceUnavailable)
			return
		}

		if !s.acceptsHandshake(handshake, current) {
			w.Header().Set("Connection", "close")
			if s.kind == servingPairOnly {
				// The handshake's own material is unexpired and its epoch is current, so
				// serve this request and let net/http close HTTP/1.1 after the response
				// or send GOAWAY on HTTP/2. The next request handshakes the current pair.
				next.ServeHTTP(w, r)
				return
			}
			http.Error(w, "TLS serving generation retired", http.StatusServiceUnavailable)
			return
		}
		next.ServeHTTP(w, r)
	})
}
