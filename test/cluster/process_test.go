package cluster

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gonacos "github.com/godeps/gonacos/pkg/client"
)

func configKey(dataID string) gonacos.ConfigKey {
	return gonacos.ConfigKey{NamespaceID: "public", GroupName: "DEFAULT_GROUP", DataID: dataID}
}

func nodeClient(n *node) (*gonacos.Client, error) {
	return gonacos.New(gonacos.Options{
		ServerURL: apiURL(n.apiAddr, ""), Token: n.token, HTTPClient: testHTTPClient,
	})
}

func nodeAPI(n *node, method, path string, values url.Values) (json.RawMessage, error) {
	address := apiURL(n.apiAddr, path)
	var body *strings.Reader
	if method == http.MethodGet || method == http.MethodDelete {
		if len(values) != 0 {
			address += "?" + values.Encode()
		}
		body = strings.NewReader("")
	} else {
		body = strings.NewReader(values.Encode())
	}
	req, err := http.NewRequest(method, address, body)
	if err != nil {
		return nil, err
	}
	if n.token != "" {
		req.Header.Set("Authorization", "Bearer "+n.token)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return doNodeRequest(req)
}

func doNodeRequest(req *http.Request) (json.RawMessage, error) {
	resp, err := testHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var result struct {
		Code int
		Data json.RawMessage
	}
	decodeErr := json.NewDecoder(resp.Body).Decode(&result)
	if resp.StatusCode != http.StatusOK || result.Code != 0 {
		return nil, &gonacos.APIError{StatusCode: resp.StatusCode, Code: result.Code}
	}
	if decodeErr != nil {
		return nil, fmt.Errorf("decode API response: %w", decodeErr)
	}
	return result.Data, nil
}

func loginAs(addr, username, password string) (string, error) {
	data, err := nodeAPI(&node{apiAddr: addr}, http.MethodPost, "/v3/auth/user/login",
		url.Values{"username": {username}, "password": {password}})
	if err != nil {
		return "", err
	}
	var result struct{ AccessToken string }
	if err := json.Unmarshal(data, &result); err != nil {
		return "", err
	}
	if result.AccessToken == "" {
		return "", fmt.Errorf("login returned an empty token")
	}
	return result.AccessToken, nil
}

func mustNodeAPI(t *testing.T, n *node, method, path string, values url.Values) json.RawMessage {
	t.Helper()
	data, err := nodeAPI(n, method, path, values)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return data
}

func mustReadConfig(t *testing.T, n *node, dataID, want string) {
	t.Helper()
	got, err := getConfig(n, dataID)
	if err != nil || got != want {
		t.Fatalf("read %s on %s: got %q, error %v; want %q", dataID, n.apiAddr, got, err, want)
	}
}

type isolatedFixture struct {
	t         *testing.T
	dir       string
	dataDir   string
	redisAddr string
}

func newIsolatedFixture(t *testing.T, redisAddr string) *isolatedFixture {
	t.Helper()
	dir := t.TempDir()
	return &isolatedFixture{t: t, dir: dir, dataDir: filepath.Join(dir, "data"), redisAddr: redisAddr}
}

func (f *isolatedFixture) environment(bootstrap bool) []string {
	env := clusterTestEnv(f.redisAddr, f.dataDir)
	if !bootstrap {
		filtered := env[:0]
		for _, value := range env {
			if !strings.HasPrefix(value, "GONACOS_ADMIN_PASSWORD=") {
				filtered = append(filtered, value)
			}
		}
		env = filtered
	}
	return append(env,
		"GONACOS_SNAPSHOT_INTERVAL=1h",
		"GONACOS_SNAPSHOT_ENCRYPTION_KEY="+base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")),
		"GONACOS_SNAPSHOT_HMAC_KEY=cluster-crash-test-hmac-key-only",
	)
}

func (f *isolatedFixture) launch(bootstrap bool) (*node, *nodeProcess) {
	f.t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		f.t.Fatal(err)
	}
	address := listener.Addr().String()
	log, err := os.CreateTemp(f.dir, "server-*.log")
	if err != nil {
		_ = listener.Close()
		f.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, testBinary, "serve", address, "--grpc-addr", "127.0.0.1:0")
	cmd.Dir, cmd.Env = f.dir, f.environment(bootstrap)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 3 * time.Second
	_ = listener.Close()
	if err := cmd.Start(); err != nil {
		cancel()
		_ = log.Close()
		f.t.Fatal(err)
	}
	p := &nodeProcess{cmd: cmd, cancel: cancel, done: make(chan struct{}), log: log, logPath: log.Name()}
	go func() {
		p.waitErr = cmd.Wait()
		close(p.done)
	}()
	f.t.Cleanup(func() {
		cancel()
		select {
		case <-p.done:
		case <-time.After(4 * time.Second):
			_ = p.cmd.Process.Kill()
			<-p.done
		}
		_ = log.Close()
		if f.t.Failed() {
			f.t.Logf("isolated server log tail:\n%s", nodeLogTail(p.logPath))
		}
	})
	return &node{apiAddr: address}, p
}

func (f *isolatedFixture) start(bootstrap bool) (*node, *nodeProcess) {
	f.t.Helper()
	n, p := f.launch(bootstrap)
	if err := waitForServer(n.apiAddr, p, 10*time.Second); err != nil {
		f.t.Fatalf("start isolated server: %v\n%s", err, nodeLogTail(p.logPath))
	}
	var err error
	n.token, err = loginAs(n.apiAddr, "nacos", adminPass)
	if err != nil {
		f.t.Fatalf("isolated administrator login: %v", err)
	}
	return n, p
}

func (p *nodeProcess) killNow(t *testing.T) {
	t.Helper()
	// Deliberately bypass the server's graceful shutdown and final snapshot.
	if err := p.cmd.Process.Kill(); err != nil {
		t.Fatalf("kill owned process: %v", err)
	}
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		t.Fatal("killed process did not exit")
	}
}

func (p *nodeProcess) stopGracefully(t *testing.T) {
	t.Helper()
	if err := p.cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.done:
		if p.waitErr != nil {
			t.Fatalf("graceful shutdown: %v\n%s", p.waitErr, nodeLogTail(p.logPath))
		}
	case <-time.After(10 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
		t.Fatal("graceful shutdown timed out")
	}
}

func (f *isolatedFixture) requireStartupFailure() {
	f.t.Helper()
	_, p := f.launch(false)
	select {
	case <-p.done:
		if p.waitErr == nil {
			f.t.Fatal("invalid durable state exited without reporting an error")
		}
	case <-time.After(4 * time.Second):
		p.killNow(f.t)
		f.t.Fatal("missing committed state did not reject startup")
	}
}
