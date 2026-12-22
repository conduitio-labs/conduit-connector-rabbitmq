// Copyright © 2026 Meroxa, Inc.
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
	"encoding/binary"
	"io"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/config"
	sdk "github.com/conduitio/conduit-connector-sdk"
	"github.com/matryer/is"
	"github.com/rabbitmq/amqp091-go"
)

// AMQP method frames (class, method) the freezing proxy can stop on.
type amqpMethod struct{ class, method uint16 }

var (
	methodConnStart      = amqpMethod{10, 10} // handshake
	methodChannelOpenOk  = amqpMethod{20, 11} // Open: conn.Channel()
	methodQueueDeclareOk = amqpMethod{50, 11} // Open: declareQueue
	methodBasicConsumeOk = amqpMethod{60, 21} // Open: ch.Consume
)

// freezeProxy forwards TCP to RabbitMQ and, once the server is about to send
// the frozen method, stops forwarding server bytes, so the client blocks
// waiting for that reply. It makes a server that stalls at an exact step.
type freezeProxy struct {
	ln     net.Listener
	target string
	freeze amqpMethod

	// clientGone is closed when a client connection to the proxy is closed.
	clientGone chan struct{}
	goneOnce   sync.Once

	mu     sync.Mutex
	conns  []net.Conn
	frozen chan struct{}
	once   sync.Once
}

func newFreezeProxy(t *testing.T, target string, freeze amqpMethod) *freezeProxy {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &freezeProxy{ln: ln, target: target, freeze: freeze, frozen: make(chan struct{}), clientGone: make(chan struct{})}
	go p.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, c := range p.conns {
			_ = c.Close()
		}
	})

	return p
}

func (p *freezeProxy) addr() string { return p.ln.Addr().String() }

func (p *freezeProxy) serve() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		up, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", p.target)
		if err != nil {
			_ = c.Close()
			continue
		}
		p.mu.Lock()
		p.conns = append(p.conns, c, up)
		p.mu.Unlock()
		go func() {
			_, _ = io.Copy(up, c)
			p.goneOnce.Do(func() { close(p.clientGone) })
		}()
		go p.downstream(c, up)
	}
}

// downstream forwards server->client AMQP frames until the frozen method.
func (p *freezeProxy) downstream(c, up net.Conn) {
	for {
		hdr := make([]byte, 7)
		if _, err := io.ReadFull(up, hdr); err != nil {
			return
		}
		size := binary.BigEndian.Uint32(hdr[3:7])
		body := make([]byte, size+1) // payload + frame end
		if _, err := io.ReadFull(up, body); err != nil {
			return
		}
		if hdr[0] == 1 && size >= 4 {
			m := amqpMethod{binary.BigEndian.Uint16(body[0:2]), binary.BigEndian.Uint16(body[2:4])}
			if m == p.freeze {
				p.once.Do(func() { close(p.frozen) })
				return // swallow this frame and everything after it
			}
		}
		if _, err := c.Write(slices.Concat(hdr, body)); err != nil {
			return
		}
	}
}

func goroutineBlockedIn(substr string) bool {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, substr) && strings.Contains(g, "rabbitmq.(*Source).Open") {
			return true
		}
	}

	return false
}

// TestSource_TeardownContract_OpenBlocked blocks Open at each step that waits
// for the server, behind the real SDK middleware, and checks that Teardown
// returns promptly (SDK v0.18 cancels the Open ctx at Teardown and skips the
// connector's Teardown after 30 s) and that Open after Teardown fails.
func TestSource_TeardownContract_OpenBlocked(t *testing.T) {
	cases := []struct {
		name   string
		freeze amqpMethod
		// stack text proving Open is blocked in that step
		inStack string
	}{
		{"handshake", methodConnStart, "amqp091-go.Open"},
		{"channel open", methodChannelOpenOk, "(*Connection).Channel"},
		{"queue declare", methodQueueDeclareOk, "(*Channel).QueueDeclare"},
		{"consume", methodBasicConsumeOk, "(*Channel).Consume"},
	}
	for _, tc := range cases {
		for _, batch := range []string{"0", "10"} {
			t.Run(tc.name+"/batch="+batch, func(t *testing.T) {
				is := is.New(t)
				ctx := context.Background()

				hostPort := strings.TrimPrefix(testURL, "amqp://guest:guest@")
				p := newFreezeProxy(t, hostPort, tc.freeze)

				src := NewSource()
				cfg := config.Config{
					"url":              "amqp://guest:guest@" + p.addr(),
					"queue.name":       "rabbitmq.queue." + strings.ReplaceAll(t.Name(), "/", "."),
					"queue.durable":    "false",
					"queue.autoDelete": "true",
					"sdk.batch.size":   batch,
				}
				is.NoErr(sdk.Util.ParseConfig(ctx, cfg, src.Config(), Connector.NewSpecification().SourceParams))

				openDone := make(chan error, 1)
				go func() { openDone <- src.Open(ctx, nil) }()

				select {
				case <-p.frozen:
				case err := <-openDone:
					t.Fatalf("Open returned before the proxy froze: %v", err)
				case <-time.After(10 * time.Second):
					t.Fatal("proxy never reached the frozen step")
				}
				// The goroutine must really be blocked in the target site,
				// or the test passes vacuously.
				deadline := time.Now().Add(5 * time.Second)
				for !goroutineBlockedIn(tc.inStack) {
					if time.Now().After(deadline) {
						t.Fatalf("Open is not blocked in %q", tc.inStack)
					}
					time.Sleep(20 * time.Millisecond)
				}

				start := time.Now()
				tdDone := make(chan error, 1)
				go func() { tdDone <- src.Teardown(ctx) }()
				select {
				case <-tdDone:
				case <-time.After(5 * time.Second):
					t.Fatal("Teardown did not return within 5s")
				}
				t.Logf("Teardown returned after %v", time.Since(start))

				select {
				case err := <-openDone:
					is.True(err != nil) // blocked Open must fail, not succeed
				case <-time.After(5 * time.Second):
					t.Fatal("Open did not return after Teardown")
				}

				is.True(src.Open(ctx, nil) != nil) // Open after Teardown errors
			})
		}
	}
}

// TestSource_TeardownContract_ReadBlocked blocks in Read on an empty queue.
func TestSource_TeardownContract_ReadBlocked(t *testing.T) {
	for _, batch := range []string{"0", "10"} {
		t.Run("batch="+batch, func(t *testing.T) {
			is := is.New(t)
			ctx := context.Background()

			src := NewSource()
			cfg := config.Config{
				"url":              testURL,
				"queue.name":       "rabbitmq.queue." + strings.ReplaceAll(t.Name(), "/", "."),
				"queue.durable":    "false",
				"queue.autoDelete": "true",
				"sdk.batch.size":   batch,
			}
			is.NoErr(sdk.Util.ParseConfig(ctx, cfg, src.Config(), Connector.NewSpecification().SourceParams))
			is.NoErr(src.Open(ctx, nil))

			readDone := make(chan error, 1)
			go func() {
				// Plain Read in passthrough; the read-ahead goroutine also
				// blocks in Source.Read when batching is on.
				_, err := src.Read(ctx)
				readDone <- err
			}()

			deadline := time.Now().Add(5 * time.Second)
			for !blockedInSourceRead() {
				if time.Now().After(deadline) {
					t.Fatal("no goroutine is blocked in Source.Read")
				}
				time.Sleep(20 * time.Millisecond)
			}

			tdDone := make(chan error, 1)
			go func() { tdDone <- src.Teardown(ctx) }()
			select {
			case <-tdDone:
			case <-time.After(5 * time.Second):
				t.Fatal("Teardown did not return within 5s")
			}
			select {
			case <-readDone:
			case <-time.After(5 * time.Second):
				t.Fatal("Read did not return after Teardown")
			}
			is.True(src.Open(ctx, nil) != nil)
		})
	}
}

func blockedInSourceRead() bool {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "rabbitmq.(*Source).Read") && strings.Contains(g, "select") {
			return true
		}
	}

	return false
}

func TestSource_TeardownContract_NoOpen(t *testing.T) {
	is := is.New(t)
	src := NewSource()
	is.NoErr(src.Teardown(context.Background()))
	is.True(src.Open(context.Background(), nil) != nil)
}

// TestSource_BatchDefaultsStayPassthrough pins the effective defaults: SDK
// v0.18 defaults sdk.batch.size to 100, which would silently turn on batching.
func TestSource_BatchDefaultsStayPassthrough(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()

	src := NewSource()

	// Before any parsing: the pin in NewSource is what makes the generated
	// spec (connector.yaml, README) say 0.
	pinned, ok := src.Config().(*SourceConfig)
	is.True(ok)
	is.True(pinned.BatchSize != nil && *pinned.BatchSize == 0)
	is.True(pinned.BatchDelay != nil && *pinned.BatchDelay == 0)

	err := sdk.Util.ParseConfig(
		ctx,
		config.Config{"url": testURL, "queue.name": "q"},
		src.Config(),
		Connector.NewSpecification().SourceParams,
	)
	is.NoErr(err)

	cfg, ok := src.Config().(*SourceConfig)
	is.True(ok)
	is.True(cfg.BatchSize != nil)
	is.True(cfg.BatchDelay != nil)
	is.Equal(*cfg.BatchSize, 0)
	is.Equal(*cfg.BatchDelay, time.Duration(0))

	params := Connector.NewSpecification().SourceParams
	is.Equal(params["sdk.batch.size"].Default, "0")
}

// TestSource_FailedOpenClosesConnection makes the broker reject the queue
// declare (PRECONDITION_FAILED: the queue exists as durable) and checks that
// the failed Open does not leave its connection open. The SDK does not promise
// to call Teardown after a failed Open.
func TestSource_FailedOpenClosesConnection(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	queueName := setupQueueName(t, is)

	// Create the queue as durable through a direct connection.
	conn, err := amqp091.Dial(testURL)
	is.NoErr(err)
	defer closeResource(is, conn)
	ch, err := conn.Channel()
	is.NoErr(err)
	_, err = ch.QueueDeclare(queueName, true, false, false, false, nil)
	is.NoErr(err)
	defer deleteQueue(is, queueName, nil)

	p := newFreezeProxy(t, strings.TrimPrefix(testURL, "amqp://guest:guest@"), amqpMethod{0, 0})
	src := &Source{}
	is.NoErr(sdk.Util.ParseConfig(ctx, config.Config{
		"url":           "amqp://guest:guest@" + p.addr(),
		"queue.name":    queueName,
		"queue.durable": "false", // conflicts with the durable queue
	}, &src.config, Connector.NewSpecification().SourceParams))

	err = src.Open(ctx, nil)
	is.True(err != nil)
	is.True(src.conn == nil && src.ch == nil)

	select {
	case <-p.clientGone: // the socket was closed by the source
	case <-time.After(5 * time.Second):
		t.Fatal("failed Open left its connection open")
	}
}
