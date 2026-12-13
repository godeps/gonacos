package grpc

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"
	"testing"
	"time"
)

func TestTransportIdentitySeparatesClientsSharingIP(t *testing.T) {
	srv := NewServer()
	srv.RegisterUnary("Request/request", func(ctx context.Context, _ Payload) (Payload, error) {
		return buildResponse("IdentityResponse", map[string]string{
			"connectionID": ConnectionIDFromContext(ctx),
			"clientIP":     ClientIPFromContext(ctx),
		}), nil
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	clientA := &http.Client{Transport: &http.Transport{MaxConnsPerHost: 1}, Timeout: 5 * time.Second}
	clientB := &http.Client{Transport: &http.Transport{MaxConnsPerHost: 1}, Timeout: 5 * time.Second}
	t.Cleanup(clientA.CloseIdleConnections)
	t.Cleanup(clientB.CloseIdleConnections)
	type identityResponse struct {
		fields     map[string]string
		connection httptrace.GotConnInfo
	}
	request := func(client *http.Client) identityResponse {
		t.Helper()
		var body bytes.Buffer
		requestPayload := Payload{Metadata: Metadata{Type: "IdentityRequest"}}
		if err := WriteFrame(&body, Frame{Payload: requestPayload.Encode()}); err != nil {
			t.Fatal(err)
		}
		// Trace the socket actually used, rather than assuming that reusing an
		// http.Client implies reusing its previous TCP connection.
		var traceMu sync.Mutex
		var connection httptrace.GotConnInfo
		trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
			traceMu.Lock()
			connection = info
			traceMu.Unlock()
		}}
		ctx := httptrace.WithClientTrace(context.Background(), trace)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+ln.Addr().String()+"/Request/request", &body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/grpc")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("unexpected response status: %d", resp.StatusCode)
		}
		frame, err := ReadFrame(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		// ReadFrame consumes only the gRPC frame, not the HTTP EOF or trailers.
		// Closing before EOF can discard a healthy keep-alive connection.
		if remaining, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatalf("read response through EOF: %v", err)
		} else if remaining != 0 {
			t.Fatalf("unexpected bytes after unary response frame: %d", remaining)
		}
		payload, err := DecodePayload(frame.Payload)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]string
		if err := json.Unmarshal(payload.Body.Value, &got); err != nil {
			t.Fatal(err)
		}
		traceMu.Lock()
		used := connection
		traceMu.Unlock()
		if used.Conn == nil {
			t.Fatal("request trace did not report a transport connection")
		}
		if got["clientIP"] != "127.0.0.1" || got["connectionID"] == "" {
			t.Fatalf("expected a transport identity on the shared loopback IP: %v", got)
		}
		return identityResponse{fields: got, connection: used}
	}

	a1, a2, b := request(clientA), request(clientA), request(clientB)
	if a1.connection.Reused || !a2.connection.Reused || a1.connection.Conn != a2.connection.Conn {
		t.Fatalf("test requests must use the same TCP connection: first reused=%v second reused=%v same socket=%v",
			a1.connection.Reused, a2.connection.Reused, a1.connection.Conn == a2.connection.Conn)
	}
	if a1.fields["connectionID"] != a2.fields["connectionID"] {
		t.Fatalf("one transport must retain its identity: first=%v second=%v", a1.fields, a2.fields)
	}
	if b.connection.Reused || b.connection.Conn == a1.connection.Conn {
		t.Fatal("independent clients must use separate TCP connections in this test")
	}
	if a1.fields["connectionID"] == b.fields["connectionID"] {
		t.Fatalf("independent transports must have distinct identities: A=%v B=%v", a1.fields, b.fields)
	}

	// A new connection from the same client must also get a new identity.
	// Neither the shared IP nor the http.Client is the identity boundary.
	clientA.CloseIdleConnections()
	a3 := request(clientA)
	if a3.connection.Reused || a3.connection.Conn == a2.connection.Conn {
		t.Fatal("closing the idle connection must force a new TCP connection")
	}
	if a3.fields["connectionID"] == a2.fields["connectionID"] || a3.fields["connectionID"] == b.fields["connectionID"] {
		t.Fatalf("a new transport must get its own identity: previous=%v new=%v B=%v", a2.fields, a3.fields, b.fields)
	}
}
