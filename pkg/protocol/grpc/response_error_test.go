package grpc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestServerAuthorizerBusinessErrorReturnsPayload(t *testing.T) {
	t.Parallel()
	srv := NewServer()
	called := false
	srv.RegisterUnary("Request/request", func(context.Context, Payload) (Payload, error) {
		called = true
		return Payload{}, nil
	})
	srv.AuthorizeRequest = func(context.Context, string, Payload) error {
		return fmt.Errorf("authorize: %w", &ResponseError{
			Response: buildResponse("ConfigQueryResponse", map[string]any{
				"resultCode": 500, "errorCode": 403, "success": false,
				"message": "config scope denied", "requestId": "request-1",
			}),
			Cause: NewStatusError(StatusPermissionDenied, "config scope denied"),
		})
	}
	req := httptest.NewRequest(http.MethodPost, "/Request/request",
		bytes.NewReader(encodeGRPCRequestBody(Payload{Metadata: Metadata{Type: "ConfigQueryRequest"}})))
	req.Header.Set("Content-Type", "application/grpc")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if called {
		t.Fatal("unauthorized request reached the business handler")
	}
	if got := w.Result().Header.Get("grpc-status"); got != "0" {
		t.Fatalf("business rejection used transport status %q", got)
	}
	frame, err := ReadFrame(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := DecodePayload(frame.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Metadata.Type != "ConfigQueryResponse" {
		t.Fatalf("response type = %q", resp.Metadata.Type)
	}
	var body struct {
		ResultCode int    `json:"resultCode"`
		ErrorCode  int    `json:"errorCode"`
		Success    bool   `json:"success"`
		RequestID  string `json:"requestId"`
	}
	if err := json.Unmarshal(resp.Body.Value, &body); err != nil {
		t.Fatal(err)
	}
	if body.ResultCode != 500 || body.ErrorCode != 403 || body.Success || body.RequestID != "request-1" {
		t.Fatalf("unexpected business rejection: %s", resp.Body.Value)
	}
}
