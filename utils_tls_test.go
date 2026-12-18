// Copyright © 2024 Meroxa, Inc.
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

package rabbitmq

import (
	"context"
	"crypto/tls"
	"fmt"
	"testing"

	"github.com/matryer/is"
)

// TestParseTLSConfig_VerifiesTheServer: the server certificate is verified in
// every build, including the ones that do not stamp a version (go build, go
// install), which report "(devel)". An earlier version turned verification off
// there.
func TestParseTLSConfig_VerifiesTheServer(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()

	cfg := Config{TLS: TLSConfig{
		Enabled:    true,
		ClientCert: "./test/certs/client.cert.pem",
		ClientKey:  "./test/certs/client.key.pem",
		CACert:     "./test/certs/ca.cert.pem",
	}}
	is.Equal(version, "(devel)") // this is the build the old code skipped verification in

	tlsConfig, err := parseTLSConfig(ctx, cfg)
	is.NoErr(err)
	is.True(!tlsConfig.InsecureSkipVerify)
	is.True(tlsConfig.RootCAs != nil)

	// A TLS server with the test server certificate (it names localhost and
	// 127.0.0.1, signed by the test CA).
	serverCert, err := tls.LoadX509KeyPair("./test/certs/server.cert.pem", "./test/certs/server.key.pem")
	is.NoErr(err)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{serverCert}, MinVersion: tls.VersionTLS12})
	is.NoErr(err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			// The handshake runs on the first read.
			go func() { _, _ = c.Read(make([]byte, 1)); _ = c.Close() }()
		}
	}()
	dial := func(c *tls.Config) error {
		conn, err := (&tls.Dialer{Config: c}).DialContext(ctx, "tcp", ln.Addr().String())
		if err != nil {
			return fmt.Errorf("dial: %w", err)
		}
		_ = conn.Close()

		return nil
	}

	// The host the certificate names: connects.
	good := tlsConfig.Clone()
	good.ServerName = "localhost"
	is.NoErr(dial(good))

	// Another host: refused, because verification is on.
	bad := tlsConfig.Clone()
	bad.ServerName = "other.example.com"
	is.True(dial(bad) != nil)

	// A server certificate from a CA the config does not trust: refused.
	noCA := tlsConfig.Clone()
	noCA.ServerName = "localhost"
	noCA.RootCAs = nil // the system roots, which do not include the test CA
	is.True(dial(noCA) != nil)
}
