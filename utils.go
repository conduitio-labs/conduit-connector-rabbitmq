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
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-connector-sdk"
	"github.com/rabbitmq/amqp091-go"
)

const (
	MetadataRabbitmqRoutingKey   = "rabbitmq.routingKey"
	MetadataRabbitmqHeaderPrefix = "rabbitmq.header."
)

type Position struct {
	DeliveryTag uint64 `json:"deliveryTag"`
	QueueName   string `json:"queueName"`
}

func (p Position) ToSdkPosition() opencdc.Position {
	bs, err := json.Marshal(p)
	if err != nil {
		// this error should not be possible
		panic(fmt.Errorf("error marshaling position to JSON: %w", err))
	}

	return opencdc.Position(bs)
}

func parsePosition(pos opencdc.Position) (Position, error) {
	var p Position
	err := json.Unmarshal([]byte(pos), &p)
	if err != nil {
		return p, fmt.Errorf("error unmarshaling position from JSON: %w", err)
	}

	return p, nil
}

func metadataToHeaders(metadata opencdc.Metadata) amqp091.Table {
	headers := amqp091.Table{}
	for k, v := range metadata {
		if key, found := strings.CutPrefix(k, MetadataRabbitmqHeaderPrefix); found {
			headers[key] = v
		}
	}

	return headers
}

func metadataFromMessage(msg amqp091.Delivery) opencdc.Metadata {
	metadata := opencdc.Metadata{}

	setKey := func(key string, v any) {
		if s, ok := v.(string); ok {
			metadata[key] = s
			return
		}

		metadata[key] = fmt.Sprintf("%v", v)
	}

	setKey("rabbitmq.queueName", msg.MessageCount)
	setKey("rabbitmq.contentType", msg.ContentType)
	setKey("rabbitmq.contentEncoding", msg.ContentEncoding)
	setKey("rabbitmq.deliveryMode", msg.DeliveryMode)
	setKey("rabbitmq.priority", msg.Priority)
	setKey("rabbitmq.correlationId", msg.CorrelationId)
	setKey("rabbitmq.replyTo", msg.ReplyTo)
	setKey("rabbitmq.expiration", msg.Expiration)
	setKey("rabbitmq.timestamp", msg.Timestamp)
	setKey("rabbitmq.type", msg.Type)
	setKey("rabbitmq.userId", msg.UserId)
	setKey("rabbitmq.appId", msg.AppId)
	setKey("rabbitmq.consumerTag", msg.ConsumerTag)
	setKey("rabbitmq.messageCount", msg.MessageCount)
	setKey("rabbitmq.deliveryTag", msg.DeliveryTag)
	setKey("rabbitmq.redelivered", msg.Redelivered)
	setKey("rabbitmq.exchange", msg.Exchange)
	setKey(MetadataRabbitmqRoutingKey, msg.RoutingKey)

	for k, v := range msg.Headers {
		// This will only set string values, ignoring everything else
		// In AMQP 1.0, only string and numeric values are supported
		setKey(MetadataRabbitmqHeaderPrefix+k, v)
	}

	return metadata
}

func parseTLSConfig(ctx context.Context, config Config) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(config.TLS.ClientCert, config.TLS.ClientKey)
	if err != nil {
		return nil, fmt.Errorf("error loading client cert: %w", err)
	}

	sdk.Logger(ctx).Debug().Msg("loaded client cert and key")

	caCert, err := os.ReadFile(config.TLS.CACert)
	if err != nil {
		return nil, fmt.Errorf("error loading CA cert: %w", err)
	}

	sdk.Logger(ctx).Debug().Msg("loaded CA cert")

	caCertPool := x509.NewCertPool()
	caCertPool.AppendCertsFromPEM(caCert)

	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS12,
		MaxVersion: tls.VersionTLS13,

		Certificates: []tls.Certificate{cert},
		RootCAs:      caCertPool,
	}

	// The server certificate is always verified against the CA and the host
	// of the URL. (An earlier version skipped verification in any build that
	// did not stamp its version, which includes `go install` and `go build`.)

	return tlsConfig, nil
}

// defaultConnectionTimeout matches the amqp091 default used by Dial and
// DialTLS, so the dial and handshake budget does not change.
const defaultConnectionTimeout = 30 * time.Second

// ampqDial connects to RabbitMQ. Unlike amqp091.Dial it honours ctx: a ctx
// cancelled during the TCP connect, the TLS handshake or the AMQP handshake
// closes the socket and makes ampqDial return. SDK v0.18 cancels the Open ctx
// at Teardown and skips the connector's Teardown if Open has not returned
// within 30 s, so an Open that ignores ctx would leak its connection.
//
// ctx only bounds the dial. Once ampqDial returns, the connection does not
// depend on ctx.
func ampqDial(ctx context.Context, config Config) (*amqp091.Connection, error) {
	uri, err := amqp091.ParseURI(config.URL)
	if err != nil {
		return nil, fmt.Errorf("error parsing RabbitMQ URL: %w", err)
	}

	connTimeout := defaultConnectionTimeout
	if uri.ConnectionTimeout != 0 {
		connTimeout = time.Duration(uri.ConnectionTimeout) * time.Millisecond
	}

	var tlsConfig *tls.Config
	if config.TLS.Enabled {
		tlsConfig, err = parseTLSConfig(ctx, config)
		if err != nil {
			return nil, fmt.Errorf("error parsing TLS config: %w", err)
		}
	}

	d := &ctxDialer{ctx: ctx, timeout: connTimeout}
	// The socket is closed when ctx is cancelled, which unblocks the TLS and
	// AMQP handshakes (they have no ctx parameter).
	defer context.AfterFunc(ctx, d.abort)()

	conn, err := amqp091.DialConfig(config.URL, amqp091.Config{
		TLSClientConfig: tlsConfig,
		Dial:            d.dial,
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = fmt.Errorf("%w: %w", ctxErr, err)
		}
		if tlsConfig != nil {
			return nil, fmt.Errorf("error dialing RabbitMQ with TLS: %w", err)
		}
		return nil, fmt.Errorf("error dialing RabbitMQ: %w", err)
	}

	return conn, nil
}

// ctxDialer dials with ctx and can abort the socket it dialed.
type ctxDialer struct {
	ctx     context.Context //nolint:containedctx // scoped to one dial
	timeout time.Duration

	mu      sync.Mutex
	raw     net.Conn
	aborted bool
}

func (d *ctxDialer) dial(network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: d.timeout}
	c, err := dialer.DialContext(d.ctx, network, addr)
	if err != nil {
		return nil, fmt.Errorf("error connecting to %s: %w", addr, err)
	}
	// Same handshake deadline as amqp091.DefaultDial; amqp091 clears it once
	// the connection is open.
	if err := c.SetDeadline(time.Now().Add(d.timeout)); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("error setting handshake deadline: %w", err)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.aborted {
		_ = c.Close()
		return nil, fmt.Errorf("dial aborted: %w", d.ctx.Err())
	}
	d.raw = c

	return c, nil
}

func (d *ctxDialer) abort() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.aborted = true
	if d.raw != nil {
		_ = d.raw.Close()
	}
}
