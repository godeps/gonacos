// Package configflow exercises the server binary, HTTP client, startup
// environment injection, and encrypted persistence together.
package configflow

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEncryptedCLIWorkflow(t *testing.T) {
	binary := os.Getenv("GONACOS_BINARY")
	if binary == "" {
		t.Skip("set GONACOS_BINARY to run subprocess integration tests")
	}
	binary, err := filepath.Abs(binary)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writePrivate := func(name, value string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	password := "config-flow-test-password"
	adminFile := writePrivate("admin-password", password)
	appFile := writePrivate("app-password", "config-flow-app-password")
	signingFile := writePrivate("auth-secret", "config-flow-test-signing-secret")
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	keyFile := writePrivate("snapshot-key", base64.StdEncoding.EncodeToString(key))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	baseURL := "http://" + address
	baseEnv := []string{}
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GONACOS_") {
			baseEnv = append(baseEnv, entry)
		}
	}
	dataDir := filepath.Join(dir, "data")
	serverArgs := []string{"serve", address, "--grpc-addr=127.0.0.1:0", "--data-dir=" + dataDir, "--auth-secret-file=" + signingFile}
	httpClient := &http.Client{Timeout: time.Second}
	start := func(bootstrap bool) func() {
		t.Helper()
		args := append(append([]string{}, serverArgs...), "--snapshot-key-file="+keyFile)
		if bootstrap {
			args = append(args, "--admin-password-file="+adminFile)
		}
		logFile, err := os.CreateTemp(dir, "server-*.log")
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(binary, args...)
		cmd.Dir, cmd.Env = dir, baseEnv
		cmd.Stdout, cmd.Stderr = logFile, logFile
		if err := cmd.Start(); err != nil {
			_ = logFile.Close()
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		stopped := false
		stop := func() {
			if stopped {
				return
			}
			stopped = true
			_ = cmd.Process.Signal(os.Interrupt)
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("server shutdown: %v", err)
				}
			case <-time.After(15 * time.Second):
				_ = cmd.Process.Kill()
				<-done
				t.Error("server did not stop gracefully")
			}
			_ = logFile.Close()
		}
		t.Cleanup(stop)
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			resp, err := httpClient.Get(baseURL + "/v3/console/health/readiness")
			if err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return stop
				}
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatal("isolated config server did not become ready")
		return stop
	}
	stop := start(true)
	api := func(path, token string, values url.Values) json.RawMessage {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, baseURL+path, strings.NewReader(values.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var result struct {
			Code int             `json:"code"`
			Data json.RawMessage `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || resp.StatusCode != 200 || result.Code != 0 {
			t.Fatalf("setup API failed: path=%s status=%d code=%d err=%v", path, resp.StatusCode, result.Code, err)
		}
		return result.Data
	}
	var login struct {
		Token string `json:"accessToken"`
	}
	if err := json.Unmarshal(api("/v3/auth/user/login", "", url.Values{"username": {"nacos"}, "password": {password}}), &login); err != nil || login.Token == "" {
		t.Fatal("administrator login failed")
	}
	api("/v3/auth/user", login.Token, url.Values{"username": {"app-reader"}, "password": {"config-flow-app-password"}})
	api("/v3/auth/role", login.Token, url.Values{"role": {"app-reader-role"}, "username": {"app-reader"}})
	api("/v3/auth/permission", login.Token, url.Values{"role": {"app-reader-role"}, "resource": {"public:hobby:config/app.env"}, "action": {"r"}})

	cli := func(input, user, passwordFile string, args ...string) ([]byte, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		// Options must precede run's explicit command separator.
		separator := len(args)
		for i, arg := range args {
			if arg == "--" {
				separator = i
				break
			}
		}
		options := []string{"--server=" + baseURL, "--group=hobby", "--data-id=app.env", "--username=" + user, "--password-file=" + passwordFile}
		all := append(append(append([]string{}, args[:separator]...), options...), args[separator:]...)
		cmd := exec.CommandContext(ctx, binary, all...)
		cmd.Env = append(append([]string{}, baseEnv...), "GONACOS_FLOW_HELPER=1", "GONACOS_TOKEN=unused-inherited-token", "GONACOS_PASSWORD=unused-inherited-password", "GONACOS_AUTH_SECRET=unused-inherited-signing-secret")
		cmd.Stdin = strings.NewReader(input)
		return cmd.CombinedOutput()
	}
	const content = "APP_NAME=hobby\nAPP_SECRET=config-flow-synthetic-secret\n"
	if _, err := cli(content, "nacos", adminFile, "config", "publish", "--type=text", "--file=-"); err != nil {
		t.Fatalf("publish: %v", err)
	}
	got, err := cli("", "app-reader", appFile, "config", "get")
	if err != nil || string(got) != content {
		t.Fatalf("scoped read failed: %v", err)
	}
	if output, err := cli(content, "app-reader", appFile, "config", "publish", "--file=-"); err == nil || bytes.Contains(output, []byte("config-flow-synthetic-secret")) {
		t.Fatal("read-only account published or a rejected write leaked content")
	}
	got, err = cli("", "app-reader", appFile, "run", "--format=dotenv", "--", os.Args[0], "-test.run=TestConfigflowChild", "--")
	if err != nil || strings.TrimSpace(string(got)) != "configuration received" {
		t.Fatalf("application injection failed: %v", err)
	}
	stop()
	snapshotFile := filepath.Join(dataDir, "snapshot.json")
	snapshot, err := os.ReadFile(snapshotFile)
	if err != nil || bytes.Contains(snapshot, []byte("config-flow-synthetic-secret")) || !bytes.Contains(snapshot, []byte("gonacos/encrypted-snapshot/v1")) {
		t.Fatal("snapshot does not contain the expected encrypted envelope")
	}
	stop = start(false)
	got, err = cli("", "app-reader", appFile, "config", "get")
	if err != nil || string(got) != content {
		t.Fatalf("encrypted restart did not restore configuration and account: %v", err)
	}
	stop()
	snapshot, err = os.ReadFile(snapshotFile)
	if err != nil {
		t.Fatal(err)
	}
	before := sha256.Sum256(snapshot)
	key[0] ^= 1
	wrongKey := writePrivate("wrong-key", base64.StdEncoding.EncodeToString(key))
	for _, keyPath := range []string{"", wrongKey} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		args := append([]string{}, serverArgs...)
		if keyPath != "" {
			args = append(args, "--snapshot-key-file="+keyPath)
		}
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, baseEnv, io.Discard, io.Discard
		err := cmd.Run()
		cancel()
		if err == nil || ctx.Err() == context.DeadlineExceeded {
			t.Fatal("missing or incorrect snapshot key did not promptly reject startup")
		}
		after, err := os.ReadFile(snapshotFile)
		if err != nil || sha256.Sum256(after) != before {
			t.Fatal("failed restore changed the stored snapshot")
		}
	}
}

func TestConfigflowChild(t *testing.T) {
	if os.Getenv("GONACOS_FLOW_HELPER") != "1" {
		return
	}
	if os.Getenv("APP_NAME") != "hobby" || os.Getenv("APP_SECRET") != "config-flow-synthetic-secret" {
		os.Exit(2)
	}
	for _, name := range []string{"GONACOS_TOKEN", "GONACOS_PASSWORD", "GONACOS_AUTH_SECRET"} {
		if os.Getenv(name) != "" {
			os.Exit(3)
		}
	}
	fmt.Println("configuration received")
	os.Exit(0)
}
