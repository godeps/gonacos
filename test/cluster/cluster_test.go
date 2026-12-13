// Package cluster validates the Redis-based three-node cluster.
// It starts three gonacos subprocesses, each with GONACOS_REDIS_ADDR set,
// and verifies that config and naming changes propagate to all nodes.
package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	gonacos "github.com/godeps/gonacos/pkg/client"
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
	testBinary     string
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

	testBinary = binary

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
	// Naming still uses Pub/Sub. Wait for actual subscriptions, rather than
	// assuming a fixed sleep means every node is ready to receive an event.
	subscribeDeadline := time.Now().Add(5 * time.Second)
	for redisServer.PubSubNumSub("gonacos:sync")["gonacos:sync"] != len(nodes) {
		if time.Now().After(subscribeDeadline) {
			fmt.Fprintln(os.Stderr, "cluster nodes did not all subscribe to Redis events")
			return 1
		}
		time.Sleep(25 * time.Millisecond)
	}
	result := m.Run()
	if result != 0 {
		for i, p := range processes {
			fmt.Fprintf(os.Stderr, "node %d log tail:\n%s\n", i, nodeLogTail(p.logPath))
		}
	}
	return result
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
	token, err := loginAs(addr, "nacos", adminPass)
	return token, err == nil
}

func apiURL(addr, path string) string {
	return fmt.Sprintf("http://%s%s", addr, path)
}

func publishConfig(n *node, dataID, content string) error {
	c, err := nodeClient(n)
	if err != nil {
		return err
	}
	return c.Publish(context.Background(), gonacos.Config{
		Key: configKey(dataID), Content: content, Type: "json",
	})
}

func getConfig(n *node, dataID string) (string, error) {
	c, err := nodeClient(n)
	if err != nil {
		return "", err
	}
	item, err := c.Get(context.Background(), configKey(dataID))
	return item.Content, err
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
	c, err := nodeClient(n)
	if err != nil {
		return err
	}
	return c.Delete(context.Background(), configKey(dataID))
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
	content := "{\"toDelete\":true}"
	if err := publishConfig(nodes[0], dataID, content); err != nil {
		t.Fatalf("publish: %v", err)
	}
	for i, n := range nodes {
		if got, err := getConfig(n, dataID); err != nil || got != content {
			t.Fatalf("node %d before delete: got %q error %v", i, got, err)
		}
	}
	if err := deleteConfig(nodes[2], dataID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	for i, n := range nodes {
		if got, err := getConfig(n, dataID); !errors.Is(err, gonacos.ErrNotFound) {
			t.Fatalf("node %d after delete: got %q error %v; want ErrNotFound", i, got, err)
		}
	}
}

func TestClusterMemberDiscovery(t *testing.T) {
	expected := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		expected[n.apiAddr] = true
	}
	for i, n := range nodes {
		data, err := nodeAPI(n, http.MethodGet, "/v3/admin/core/cluster/node/list", nil)
		if err != nil {
			t.Fatalf("node %d: list members: %v", i, err)
		}
		var members []struct {
			ID     string
			IP     string
			Port   int
			IsSelf bool
		}
		if err := json.Unmarshal(data, &members); err != nil {
			t.Fatalf("node %d: decode members: %v", i, err)
		}
		ids, addresses := map[string]bool{}, map[string]bool{}
		selfCount := 0
		for _, member := range members {
			address := net.JoinHostPort(member.IP, strconv.Itoa(member.Port))
			if member.ID == "" || ids[member.ID] || addresses[address] || !expected[address] {
				t.Fatalf("node %d: duplicate or unexpected member: %+v", i, member)
			}
			ids[member.ID], addresses[address] = true, true
			if member.IsSelf {
				selfCount++
				if address != n.apiAddr {
					t.Fatalf("node %d: another process marked self: %+v", i, member)
				}
			}
		}
		if len(ids) != len(nodes) || len(addresses) != len(expected) || selfCount != 1 {
			t.Fatalf("node %d: member list = %+v; want three distinct test nodes", i, members)
		}
	}
}

func publishBetaConfig(n *node, dataID, content, betaIPs string) error {
	values := url.Values{
		"dataId": {dataID}, "groupName": {"DEFAULT_GROUP"}, "namespaceId": {"public"},
		"content": {content}, "type": {"json"}, "betaIps": {betaIPs},
	}
	// The beta selector is a protocol header, separate from the form.
	req, err := http.NewRequest(http.MethodPost, apiURL(n.apiAddr, "/v3/admin/cs/config"), strings.NewReader(values.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+n.token)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("betaIps", betaIPs)
	_, err = doNodeRequest(req)
	return err
}

func getBetaConfig(n *node, dataID string) (string, error) {
	data, err := nodeAPI(n, http.MethodGet, "/v3/admin/cs/config/beta", url.Values{
		"dataId": {dataID}, "groupName": {"DEFAULT_GROUP"}, "namespaceId": {"public"},
	})
	if err != nil {
		return "", err
	}
	var item struct{ Content string }
	if err := json.Unmarshal(data, &item); err != nil {
		return "", err
	}
	return item.Content, nil
}

func deleteBetaConfig(n *node, dataID string) error {
	_, err := nodeAPI(n, http.MethodDelete, "/v3/admin/cs/config/beta", url.Values{
		"dataId": {dataID}, "groupName": {"DEFAULT_GROUP"}, "namespaceId": {"public"},
	})
	return err
}

func TestBetaConfigPropagates(t *testing.T) {
	dataID := "cluster-beta-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	content := "{\"beta\":true}"
	if err := publishBetaConfig(nodes[0], dataID, content, "10.200.0.1"); err != nil {
		t.Fatalf("publish beta on node 0: %v", err)
	}
	for i, n := range nodes {
		if got, err := getBetaConfig(n, dataID); err != nil || got != content {
			t.Fatalf("node %d: beta content = %q, error = %v", i, got, err)
		}
	}
	if err := deleteBetaConfig(nodes[2], dataID); err != nil {
		t.Fatalf("delete beta: %v", err)
	}
	for i, n := range nodes {
		if got, err := getBetaConfig(n, dataID); !errors.Is(err, gonacos.ErrNotFound) {
			t.Fatalf("node %d: beta after delete = %q, error = %v; want ErrNotFound", i, got, err)
		}
	}
}
