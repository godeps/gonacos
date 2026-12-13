package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func configTestServer(t *testing.T, content, contentType string, status int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v3/client/cs/config" {
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer cli-test-token" {
			t.Error("access token missing")
		}
		if r.URL.Query().Get("dataId") != "app.env" {
			t.Error("configuration key missing")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status != http.StatusOK {
			_, _ = io.WriteString(w, `{"code":403,"message":"denied"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0, "message": "success",
			"data": map[string]any{"content": content, "contentType": contentType, "resultCode": 200, "md5": "test-md5", "dataId": "app.env"},
		})
	}))
}

func prepareClientEnvironment(t *testing.T, url string) {
	t.Helper()
	t.Setenv("GONACOS_SERVER", url)
	t.Setenv("GONACOS_TOKEN", "cli-test-token")
	t.Setenv("GONACOS_USERNAME", "")
	t.Setenv("GONACOS_PASSWORD", "")
	t.Setenv("GONACOS_NAMESPACE", "public")
	t.Setenv("GONACOS_GROUP", "DEFAULT_GROUP")
}

func TestConfigGetAndPrivateOutput(t *testing.T) {
	content := "MODEL_API_KEY=synthetic-test-key\n"
	srv := configTestServer(t, content, "text", http.StatusOK)
	defer srv.Close()
	prepareClientEnvironment(t, srv.URL)
	var out, errOut bytes.Buffer
	code, err := runCLI(context.Background(), []string{"config", "get", "--data-id=app.env"}, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 0 || out.String() != content {
		t.Fatalf("get: code=%d err=%v output=%q", code, err, out.String())
	}
	path := filepath.Join(t.TempDir(), "app.env")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	code, err = runCLI(context.Background(), []string{"config", "get", "--data-id=app.env", "--out=" + path}, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 0 || out.Len() != 0 {
		t.Fatalf("file output: code=%d err=%v", code, err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != content {
		t.Fatal("configuration file not written")
	}
	info, err := os.Stat(path)
	if err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatal("configuration output must be private")
	}
}

func TestConfigPublishFromStdin(t *testing.T) {
	const content = "MODEL_API_KEY=synthetic-test-key\n"
	var received string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v3/console/cs/config" {
			t.Errorf("unexpected publish request %s %s", r.Method, r.URL.Path)
		}
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		received = r.Form.Get("content")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"message":"success","data":true}`)
	}))
	defer srv.Close()
	prepareClientEnvironment(t, srv.URL)
	var out, errOut bytes.Buffer
	code, err := runCLI(context.Background(), []string{"config", "publish", "--data-id=app.env", "--file=-"}, strings.NewReader(content), &out, &errOut)
	if err != nil || code != 0 || received != content {
		t.Fatalf("publish: code=%d err=%v", code, err)
	}
	if strings.Contains(out.String()+errOut.String(), "synthetic-test-key") {
		t.Fatal("publish printed configuration content")
	}
}

func TestRunInjectsEnvironmentWithoutShellExpansionOrManagerCredentials(t *testing.T) {
	content := "APP_TEST_VALUE=remote-value\nAPP_LITERAL='$(this-is-literal)'\n"
	srv := configTestServer(t, content, "text", http.StatusOK)
	defer srv.Close()
	prepareClientEnvironment(t, srv.URL)
	t.Setenv("GO_WANT_CLI_HELPER", "1")
	t.Setenv("GONACOS_PASSWORD", "bootstrap-password")
	t.Setenv("GONACOS_AUTH_SECRET", "server-signing-secret")
	t.Setenv("GONACOS_ADMIN_PASSWORD", "administrator-password")
	t.Setenv("GONACOS_SNAPSHOT_ENCRYPTION_KEY", "snapshot-key")
	t.Setenv("APP_TEST_VALUE", "local-value")
	for _, preferLocal := range []bool{false, true} {
		var out, errOut bytes.Buffer
		args := []string{"run", "--data-id=app.env"}
		if preferLocal {
			args = append(args, "--prefer-local")
		}
		args = append(args, "--", os.Args[0], "-test.run=TestCLIHelperProcess", "--", "environment")
		code, err := runCLI(context.Background(), args, strings.NewReader(""), &out, &errOut)
		if err != nil || code != 0 {
			t.Fatalf("run: code=%d err=%v stderr=%s", code, err, errOut.String())
		}
		var got map[string]string
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("child output: %v: %s", err, out.String())
		}
		want := "remote-value"
		if preferLocal {
			want = "local-value"
		}
		if got["value"] != want || got["literal"] != "$(this-is-literal)" {
			t.Fatalf("environment not injected: %#v", got)
		}
		for _, key := range []string{"token", "password", "signing", "admin", "encryption"} {
			if got[key] != "" {
				t.Errorf("manager credential %s inherited by child", key)
			}
		}
	}
}

func TestRunPreservesChildExitCode(t *testing.T) {
	srv := configTestServer(t, "APP_TEST_VALUE=value\n", "text", http.StatusOK)
	defer srv.Close()
	prepareClientEnvironment(t, srv.URL)
	t.Setenv("GO_WANT_CLI_HELPER", "1")
	var out, errOut bytes.Buffer
	args := []string{"run", "--data-id=app.env", "--", os.Args[0], "-test.run=TestCLIHelperProcess", "--", "exit", "23"}
	code, err := runCLI(context.Background(), args, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 23 {
		t.Fatalf("got code=%d err=%v, want child exit 23", code, err)
	}
}

func TestRunDoesNotStartChildAfterFetchOrParseFailure(t *testing.T) {
	for _, tc := range []struct {
		name, content, kind string
		status              int
	}{
		{"denied", "", "text", http.StatusForbidden},
		{"duplicate", "APP_TEST_VALUE=a\nAPP_TEST_VALUE=b\n", "text", http.StatusOK},
		{"nested", `{"APP_TEST_VALUE":{"nested":"secret"}}`, "json", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := configTestServer(t, tc.content, tc.kind, tc.status)
			defer srv.Close()
			prepareClientEnvironment(t, srv.URL)
			t.Setenv("GO_WANT_CLI_HELPER", "1")
			marker := filepath.Join(t.TempDir(), "started")
			var out, errOut bytes.Buffer
			args := []string{"run", "--data-id=app.env", "--", os.Args[0], "-test.run=TestCLIHelperProcess", "--", "marker", marker}
			code, err := runCLI(context.Background(), args, strings.NewReader(""), &out, &errOut)
			if err == nil || code == 0 {
				t.Fatal("run accepted an invalid or inaccessible config")
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatal("child started before configuration validation")
			}
		})
	}
}

func TestCredentialFileAndMissingRunDelimiter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credential")
	if err := os.WriteFile(path, []byte("  preserve spaces  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readCredentialFile(path)
	if err != nil || got != "  preserve spaces  " {
		t.Fatal("credential file changed meaningful spaces")
	}
	if err := os.WriteFile(path, []byte("first\nsecond"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readCredentialFile(path); err == nil || strings.Contains(err.Error(), "second") {
		t.Fatal("multiline credential must fail without printing content")
	}
	code, err := runCLI(context.Background(), []string{"run", "--data-id=app.env", "echo", "hello"}, strings.NewReader(""), io.Discard, io.Discard)
	if code != 2 || err == nil {
		t.Fatal("run accepted a command without an explicit delimiter")
	}
}

func TestCLIHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_CLI_HELPER") != "1" {
		return
	}
	args := os.Args
	for len(args) > 0 && args[0] != "--" {
		args = args[1:]
	}
	if len(args) < 2 {
		os.Exit(2)
	}
	switch args[1] {
	case "environment":
		_ = json.NewEncoder(os.Stdout).Encode(map[string]string{
			"value": os.Getenv("APP_TEST_VALUE"), "literal": os.Getenv("APP_LITERAL"),
			"token": os.Getenv("GONACOS_TOKEN"), "password": os.Getenv("GONACOS_PASSWORD"),
			"signing": os.Getenv("GONACOS_AUTH_SECRET"), "admin": os.Getenv("GONACOS_ADMIN_PASSWORD"),
			"encryption": os.Getenv("GONACOS_SNAPSHOT_ENCRYPTION_KEY"),
		})
	case "exit":
		code, _ := strconv.Atoi(args[2])
		os.Exit(code)
	case "marker":
		if err := os.WriteFile(args[2], []byte("started"), 0o600); err != nil {
			os.Exit(3)
		}
	}
	os.Exit(0)
}
