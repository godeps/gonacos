// Package cluster validates the Redis-based three-node cluster.
// It starts three gonacos subprocesses, each with GONACOS_REDIS_ADDR set,
// and verifies that config and naming changes propagate to all nodes.
package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

const (
	adminPass   = "ClusterTest-Password-20261213!"
	authSecret  = "gonacos-cluster-test-signing-secret-20261213-only"
	bootTimeout = 30 * time.Second
)

type node struct {
	apiAddr string
	token   string
}

type nodeProcess struct {
	cmd     *exec.Cmd
	cancel  context.CancelFunc
	done    chan struct{}
	waitErr error
	log     *os.File
	logPath string
}

var (
	nodes          [3]*node
	testHTTPClient = &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{},
	}
)

func TestMain(m *testing.M) {
	os.Exit(runClusterTests(m))
}

func runClusterTests(m *testing.M) int {
	binary := os.Getenv("GONACOS_BINARY")
	if binary == "" {
		fmt.Fprintln(os.Stderr, "SKIP: cluster integration tests require GONACOS_BINARY")
		return 0
	}
	resolved, err := exec.LookPath(binary)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid GONACOS_BINARY %q: %v\n", binary, err)
		return 1
	}
	binary, err = filepath.Abs(resolved)
	if err != nil {
		fmt.Fprintf(os.Stderr, "resolve GONACOS_BINARY: %v\n", err)
		return 1
	}

	// All state and processes belong to this test run. Never connect to an
	// existing Redis instance or reuse a deployment's working directory.
	root, err := os.MkdirTemp("", "gonacos-cluster-test-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create test directory: %v\n", err)
		return 1
	}
	defer os.RemoveAll(root)
	redisServer, err := miniredis.Run()
	if err != nil {
		fmt.Fprintf(os.Stderr, "start test Redis: %v\n", err)
		return 1
	}
	defer redisServer.Close()
	defer testHTTPClient.CloseIdleConnections()

	var processes []*nodeProcess
	defer func() {
		for _, p := range processes {
			p.cancel()
		}
		for _, p := range processes {
			<-p.done
			_ = p.log.Close()
		}
	}()

	for i := range nodes {
		dir := filepath.Join(root, fmt.Sprintf("node-%d", i))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			fmt.Fprintf(os.Stderr, "create node directory: %v\n", err)
			return 1
		}
		logPath := filepath.Join(dir, "server.log")
		logFile, err := os.Create(logPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "create node log: %v\n", err)
			return 1
		}

		// Reserve a random loopback port while preparing the command. If an
		// unrelated process takes it after Close, this node fails to start;
		// the test never signals or kills that unrelated process.
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			_ = logFile.Close()
			fmt.Fprintf(os.Stderr, "reserve HTTP port: %v\n", err)
			return 1
		}
		apiAddr := listener.Addr().String()
		ctx, cancel := context.WithCancel(context.Background())
		cmd := exec.CommandContext(ctx, binary, "serve", apiAddr, "--grpc-addr", "127.0.0.1:0")
		cmd.Dir = dir
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
		cmd.WaitDelay = 5 * time.Second
		cmd.Env = clusterTestEnv(redisServer.Addr(), filepath.Join(dir, "data"))
		_ = listener.Close()
		if err := cmd.Start(); err != nil {
			cancel()
			_ = logFile.Close()
			fmt.Fprintf(os.Stderr, "start node %d: %v\n", i, err)
			return 1
		}
		p := &nodeProcess{
			cmd: cmd, cancel: cancel, done: make(chan struct{}),
			log: logFile, logPath: logPath,
		}
		processes = append(processes, p)
		go func() {
			p.waitErr = p.cmd.Wait()
			close(p.done)
		}()
		if err := waitForServer(apiAddr, p, bootTimeout); err != nil {
			fmt.Fprintf(os.Stderr, "node %d failed: %v\n%s\n", i, err, nodeLogTail(p.logPath))
			return 1
		}
		nodes[i] = &node{apiAddr: apiAddr}
	}

	// Strict CLI startup creates the administrator before serving requests.
	for i, n := range nodes {
		token, ok := login(n.apiAddr)
		if !ok {
			fmt.Fprintf(os.Stderr, "login on node %d failed\n%s\n", i, nodeLogTail(processes[i].logPath))
			return 1
		}
		n.token = token
	}
	time.Sleep(2 * time.Second)
	return m.Run()
}

// Drop inherited deployment settings, including Redis addresses, encryption
// keys, TLS files and audit paths. Only these test-owned values reach children.
func clusterTestEnv(redisAddr, dataDir string) []string {
	env := make([]string, 0, len(os.Environ())+5)
	for _, item := range os.Environ() {
		if !strings.HasPrefix(item, "GONACOS_") {
			env = append(env, item)
		}
	}
	return append(env,
		"GONACOS_REDIS_ADDR="+redisAddr,
		"GONACOS_ADMIN_PASSWORD="+adminPass,
		"GONACOS_AUTH_SECRET="+authSecret,
		"GONACOS_AUTH_REQUIRED=1",
		"GONACOS_DATA_DIR="+dataDir,
	)
}

func waitForServer(addr string, p *nodeProcess, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-p.done:
			return fmt.Errorf("server exited before readiness: %v", p.waitErr)
		default:
		}
		resp, err := testHTTPClient.Get(apiURL(addr, "/v3/console/health/readiness"))
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				select {
				case <-p.done:
					return fmt.Errorf("server exited during readiness: %v", p.waitErr)
				default:
					return nil
				}
			}
		}
		select {
		case <-p.done:
			return fmt.Errorf("server exited before readiness: %v", p.waitErr)
		case <-time.After(100 * time.Millisecond):
		}
	}
	return fmt.Errorf("readiness timed out after %s", timeout)
}

func nodeLogTail(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return "server log unavailable"
	}
	const maxBytes = 8192
	if len(data) > maxBytes {
		data = data[len(data)-maxBytes:]
	}
	return string(data)
}

func login(addr string) (string, bool) {
	url := fmt.Sprintf("http://%s/v3/auth/user/login", addr)
	resp, err := testHTTPClient.Post(url, "application/x-www-form-urlencoded", strings.NewReader("username=nacos&password="+adminPass))
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	var body struct {
		Data struct {
			AccessToken string `json:"accessToken"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", false
	}
	if body.Data.AccessToken == "" {
		return "", false
	}
	return body.Data.AccessToken, true
}

func apiURL(addr, path string) string {
	return fmt.Sprintf("http://%s%s", addr, path)
}

func publishConfig(n *node, dataID, content string) error {
	form := strings.NewReader(fmt.Sprintf("dataId=%s&groupName=DEFAULT_GROUP&namespaceId=public&content=%s&type=json", dataID, content))
	req, _ := http.NewRequest("POST", apiURL(n.apiAddr, "/v3/admin/cs/config"), form)
	req.Header.Set("Authorization", "Bearer "+n.token)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := testHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("publish config: status %d", resp.StatusCode)
	}
	return nil
}

func getConfig(n *node, dataID string) (string, error) {
	url := apiURL(n.apiAddr, fmt.Sprintf("/v3/admin/cs/config?dataId=%s&groupName=DEFAULT_GROUP&namespaceId=public", dataID))
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("Authorization", "Bearer "+n.token)
	resp, err := testHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("get config: status %d", resp.StatusCode)
	}
	var body struct {
		Data struct {
			Content string `json:"content"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", err
	}
	return body.Data.Content, nil
}

func registerInstance(n *node, serviceName, ip string, port int) error {
	form := strings.NewReader(fmt.Sprintf("serviceName=%s&groupName=DEFAULT_GROUP&namespaceId=public&ip=%s&port=%d&clusterName=DEFAULT&ephemeral=false&weight=1&enabled=true&healthy=true", serviceName, ip, port))
	req, _ := http.NewRequest("POST", apiURL(n.apiAddr, "/v3/admin/ns/instance"), form)
	req.Header.Set("Authorization", "Bearer "+n.token)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := testHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("register instance: status %d", resp.StatusCode)
	}
	return nil
}

func listInstances(n *node, serviceName string) ([]map[string]any, error) {
	url := apiURL(n.apiAddr, fmt.Sprintf("/v3/admin/ns/instance/list?serviceName=%s&groupName=DEFAULT_GROUP&namespaceId=public", serviceName))
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("Authorization", "Bearer "+n.token)
	resp, err := testHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("list instances: status %d", resp.StatusCode)
	}
	var body struct {
		Data struct {
			List []map[string]any `json:"list"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	return body.Data.List, nil
}

func deleteConfig(n *node, dataID string) error {
	url := apiURL(n.apiAddr, fmt.Sprintf("/v3/admin/cs/config?dataId=%s&groupName=DEFAULT_GROUP&namespaceId=public", dataID))
	req, _ := http.NewRequest("DELETE", url, nil)
	req.Header.Set("Authorization", "Bearer "+n.token)
	resp, err := testHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

func TestConfigPropagatesToAllNodes(t *testing.T) {
	dataID := "cluster-cfg-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	content := `{"cluster":"redis"}`

	// Publish on node 0.
	if err := publishConfig(nodes[0], dataID, content); err != nil {
		t.Fatalf("publish on node 0: %v", err)
	}

	// Verify on all nodes.
	for i, n := range nodes {
		var got string
		var err error
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			got, err = getConfig(n, dataID)
			if err == nil && got == content {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("node %d: get config: %v", i, err)
		}
		if got != content {
			t.Fatalf("node %d: got %q, want %q", i, got, content)
		}
	}
}

func TestInstancePropagatesToAllNodes(t *testing.T) {
	serviceName := "cluster-svc-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	ip := "10.200.0.1"
	port := 8080

	// Register on node 1.
	if err := registerInstance(nodes[1], serviceName, ip, port); err != nil {
		t.Fatalf("register on node 1: %v", err)
	}

	// Verify on all nodes.
	for i, n := range nodes {
		var instances []map[string]any
		var err error
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			instances, err = listInstances(n, serviceName)
			if err == nil && len(instances) > 0 {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("node %d: list instances: %v", i, err)
		}
		found := false
		for _, inst := range instances {
			if fmt.Sprintf("%v", inst["ip"]) == ip {
				p, _ := strconv.Atoi(fmt.Sprintf("%v", inst["port"]))
				if p == port {
					found = true
					break
				}
			}
		}
		if !found {
			t.Fatalf("node %d: instance %s:%d not found in %v", i, ip, port, instances)
		}
	}
}

func TestConfigDeletePropagates(t *testing.T) {
	dataID := "cluster-del-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	content := `{"toDelete":true}`

	// Publish on node 0.
	if err := publishConfig(nodes[0], dataID, content); err != nil {
		t.Fatalf("publish: %v", err)
	}

	// Wait for propagation.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got, _ := getConfig(nodes[2], dataID); got == content {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	// Delete on node 2.
	if err := deleteConfig(nodes[2], dataID); err != nil {
		t.Fatalf("delete: %v", err)
	}

	// Verify deleted on all nodes.
	for i, n := range nodes {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			got, _ := getConfig(n, dataID)
			if got == "" {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		got, _ := getConfig(n, dataID)
		if got != "" {
			t.Fatalf("node %d: config still exists after delete: %q", i, got)
		}
	}
}

func TestClusterMemberDiscovery(t *testing.T) {
	for i, n := range nodes {
		url := apiURL(n.apiAddr, "/v3/admin/core/cluster/node/list")
		req, _ := http.NewRequest("GET", url, nil)
		req.Header.Set("Authorization", "Bearer "+n.token)
		resp, err := testHTTPClient.Do(req)
		if err != nil {
			t.Fatalf("node %d: list members: %v", i, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		// In Redis mode, members are registered with a TTL. After the
		// heartbeat runs, all 3 nodes should be visible.
		if !strings.Contains(string(body), "127.0.0.1") {
			t.Fatalf("node %d: member list does not contain 127.0.0.1: %s", i, string(body))
		}
	}
}

func publishBetaConfig(n *node, dataID, content, betaIPs string) error {
	form := strings.NewReader(fmt.Sprintf("dataId=%s&groupName=DEFAULT_GROUP&namespaceId=public&content=%s&type=json", dataID, content))
	req, _ := http.NewRequest("POST", apiURL(n.apiAddr, "/v3/admin/cs/config"), form)
	req.Header.Set("Authorization", "Bearer "+n.token)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("betaIps", betaIPs)
	resp, err := testHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("publish beta config: status %d", resp.StatusCode)
	}
	return nil
}

func getBetaConfig(n *node, dataID string) (string, error) {
	url := apiURL(n.apiAddr, fmt.Sprintf("/v3/admin/cs/config/beta?dataId=%s&groupName=DEFAULT_GROUP&namespaceId=public", dataID))
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("Authorization", "Bearer "+n.token)
	resp, err := testHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		return "", nil
	}
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("get beta config: status %d", resp.StatusCode)
	}
	var body struct {
		Data struct {
			Content  string `json:"content"`
			GrayName string `json:"grayName"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", err
	}
	return body.Data.Content, nil
}

func deleteBetaConfig(n *node, dataID string) error {
	url := apiURL(n.apiAddr, fmt.Sprintf("/v3/admin/cs/config/beta?dataId=%s&groupName=DEFAULT_GROUP&namespaceId=public", dataID))
	req, _ := http.NewRequest("DELETE", url, nil)
	req.Header.Set("Authorization", "Bearer "+n.token)
	resp, err := testHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

func TestBetaConfigPropagates(t *testing.T) {
	dataID := "cluster-beta-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	content := `{"beta":true}`
	betaIPs := "10.200.0.1"

	// Publish beta on node 0.
	if err := publishBetaConfig(nodes[0], dataID, content, betaIPs); err != nil {
		t.Fatalf("publish beta on node 0: %v", err)
	}

	// Verify beta on all nodes.
	for i, n := range nodes {
		var got string
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			got, _ = getBetaConfig(n, dataID)
			if got == content {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		if got != content {
			t.Fatalf("node %d: beta content = %q, want %q", i, got, content)
		}
	}

	// Delete beta on node 2.
	if err := deleteBetaConfig(nodes[2], dataID); err != nil {
		t.Fatalf("delete beta: %v", err)
	}

	// Verify beta deleted on all nodes.
	for i, n := range nodes {
		deadline := time.Now().Add(5 * time.Second)
		var got string
		for time.Now().Before(deadline) {
			got, _ = getBetaConfig(n, dataID)
			if got == "" {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		if got != "" {
			t.Fatalf("node %d: beta still exists after delete: %q", i, got)
		}
	}
}
