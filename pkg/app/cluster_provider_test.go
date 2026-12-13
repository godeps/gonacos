package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/godeps/gonacos/pkg/cluster"
)

func TestClusterMemberProviderHTTP(t *testing.T) {
	bundle := NewServiceBundle()
	t.Cleanup(bundle.Config.Stop)
	if _, err := bundle.Auth.BootstrapAdmin("cluster-provider-test-password"); err != nil {
		t.Fatal(err)
	}
	login, err := bundle.Auth.Login("nacos", "cluster-provider-test-password")
	if err != nil {
		t.Fatal(err)
	}
	bundle.Cluster.SetMode(cluster.ModeRedis)
	if err := bundle.Cluster.SetLocalMember(cluster.Member{ID: "node-b", IP: "127.0.0.1", Port: 41002}); err != nil {
		t.Fatal(err)
	}
	type contextKey struct{}
	unavailable := false
	bundle.Cluster.SetMemberProvider(func(ctx context.Context) ([]*cluster.Member, error) {
		if ctx.Value(contextKey{}) != true {
			t.Error("HTTP request context was not passed to membership discovery")
		}
		if unavailable {
			return nil, errors.New("provider-private-secret")
		}
		return []*cluster.Member{
			{ID: "node-a", IP: "127.0.0.1", Port: 41001},
			{ID: "node-b", IP: "127.0.0.1", Port: 41002},
			{ID: "node-c", IP: "127.0.0.1", Port: 41003},
		}, nil
	})
	handler := NewHandlerWithServices("../..", bundle)
	cases := []struct {
		method, path, shape string
		values              url.Values
	}{
		{http.MethodGet, "/v3/admin/core/cluster/node/list", "list", nil},
		{http.MethodGet, "/v3/console/core/cluster/nodes", "list", nil},
		{http.MethodGet, "/v3/admin/core/cluster/lookup", "list", nil},
		{http.MethodPut, "/v3/admin/core/cluster/lookup", "list", url.Values{"type": {"health"}}},
		{http.MethodPut, "/v3/admin/core/cluster/node/list", "list", url.Values{"members": {"[]"}}},
		{http.MethodGet, "/v3/admin/core/cluster/status", "status", nil},
		{http.MethodGet, "/v3/admin/core/loader/cluster", "loader", nil},
	}
	request := func(method, path string, values url.Values) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(values.Encode()))
		r = r.WithContext(context.WithValue(r.Context(), contextKey{}, true))
		r.Header.Set("Authorization", "Bearer "+login.AccessToken)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			w := request(tc.method, tc.path, tc.values)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.Bytes())
			}
			var response struct {
				Code int
				Data json.RawMessage
			}
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.Code != 0 {
				t.Fatalf("response: %s error=%v", w.Body.Bytes(), err)
			}
			switch tc.shape {
			case "list":
				var members []*cluster.Member
				if err := json.Unmarshal(response.Data, &members); err != nil || len(members) != 3 {
					t.Fatalf("live member list=%s error=%v", response.Data, err)
				}
				var selfCount int
				for _, member := range members {
					if member.IsSelf {
						selfCount++
						if member.ID != "node-b" {
							t.Fatal("wrong local member")
						}
					}
				}
				if selfCount != 1 {
					t.Fatalf("selfCount=%d", selfCount)
				}
			case "status":
				var status struct{ MemberCount int }
				if err := json.Unmarshal(response.Data, &status); err != nil || status.MemberCount != 3 {
					t.Fatalf("live status=%s error=%v", response.Data, err)
				}
			case "loader":
				var metrics struct{ Members []*cluster.Member }
				if err := json.Unmarshal(response.Data, &metrics); err != nil || len(metrics.Members) != 3 {
					t.Fatalf("live loader metrics=%s error=%v", response.Data, err)
				}
			}
		})
	}
	unavailable = true
	for _, tc := range cases {
		w := request(tc.method, tc.path, tc.values)
		if w.Code != http.StatusServiceUnavailable || bytes.Contains(w.Body.Bytes(), []byte("provider-private-secret")) {
			t.Fatalf("%s %s backend failure: status=%d body=%s", tc.method, tc.path, w.Code, w.Body.Bytes())
		}
	}
}
