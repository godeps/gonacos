// Package sdkcompat validates gonacos against the real nacos-sdk-go v2.
// These integration tests start a gonacos subprocess, bootstrap the admin
// user, and exercise config + naming operations through the SDK.
package sdkcompat

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nacos-group/nacos-sdk-go/v2/clients"
	"github.com/nacos-group/nacos-sdk-go/v2/clients/config_client"
	"github.com/nacos-group/nacos-sdk-go/v2/clients/naming_client"
	"github.com/nacos-group/nacos-sdk-go/v2/common/constant"
	"github.com/nacos-group/nacos-sdk-go/v2/vo"
)

const (
	serverPort    = 18848
	grpcPort      = 19848
	serverHost    = "127.0.0.1"
	adminPassword = "config-test-password"
)

var (
	configClient config_client.IConfigClient
	namingClient naming_client.INamingClient
)

func TestMain(m *testing.M) { os.Exit(runIntegrationSuite(m)) }

func runIntegrationSuite(m *testing.M) int {
	binary := os.Getenv("GONACOS_BINARY")
	if binary == "" {
		fmt.Fprintln(os.Stderr, "SKIP sdkcompat: set GONACOS_BINARY to run subprocess integration tests")
		return 0
	}
	binary, err := filepath.Abs(binary)
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid GONACOS_BINARY path")
		return 1
	}
	if _, err := os.Stat(binary); err != nil {
		fmt.Fprintf(os.Stderr, "gonacos binary unavailable: %v\n", err)
		return 1
	}
	dir, err := os.MkdirTemp("", "gonacos-sdkcompat-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	logFile, err := os.Create(filepath.Join(dir, "server.log"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer logFile.Close()
	address := net.JoinHostPort(serverHost, strconv.Itoa(serverPort))
	if conn, err := net.DialTimeout("tcp", address, time.Second); err == nil {
		conn.Close()
		fmt.Fprintf(os.Stderr, "port %d already in use; no existing process was changed\n", serverPort)
		return 1
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "serve", address,
		"--grpc-addr="+net.JoinHostPort(serverHost, strconv.Itoa(grpcPort)),
		"--data-dir="+filepath.Join(dir, "data"))
	cmd.Dir = dir
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GONACOS_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "GONACOS_ADMIN_PASSWORD="+adminPassword,
		"GONACOS_AUTH_SECRET=sdkcompat-test-signing-secret")
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "start gonacos: %v\n", err)
		return 1
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	if !waitForServer(serverHost, serverPort, 10*time.Second) {
		data, _ := os.ReadFile(logFile.Name())
		fmt.Fprintf(os.Stderr, "gonacos did not become ready: %s\n", data)
		return 1
	}
	if !initSDK() {
		return 1
	}

	return m.Run()
}

func waitForServer(host string, port int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 500*time.Millisecond)
		if err == nil {
			conn.Close()
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

func initSDK() bool {
	sc := []constant.ServerConfig{
		{
			IpAddr: serverHost,
			Port:   uint64(serverPort),
		},
	}
	cc := constant.ClientConfig{
		Username:            "nacos",
		Password:            adminPassword,
		NamespaceId:         "public",
		TimeoutMs:           5000,
		LogLevel:            "debug",
		AppendToStdout:      true,
		NotLoadCacheAtStart: true,
	}

	cp := vo.NacosClientParam{
		ClientConfig:  &cc,
		ServerConfigs: sc,
	}

	cfg, err := clients.NewConfigClient(cp)
	if err != nil {
		fmt.Fprintf(os.Stderr, "create config client: %v\n", err)
		return false
	}
	configClient = cfg

	naming, err := clients.NewNamingClient(cp)
	if err != nil {
		fmt.Fprintf(os.Stderr, "create naming client: %v\n", err)
		return false
	}
	namingClient = naming
	return true
}

func TestConfigPublishAndGet(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	dataID := "test-config-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	group := "DEFAULT_GROUP"
	content := `{"key":"value"}`

	ok, err := configClient.PublishConfig(vo.ConfigParam{
		DataId:  dataID,
		Group:   group,
		Content: content,
		Type:    "json",
	})
	if err != nil {
		t.Fatalf("publish config: %v", err)
	}
	if !ok {
		t.Fatal("publish returned false")
	}

	got, err := configClient.GetConfig(vo.ConfigParam{
		DataId: dataID,
		Group:  group,
	})
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	if got != content {
		t.Fatalf("got %q, want %q", got, content)
	}
	_ = ctx
}

func TestConfigDelete(t *testing.T) {
	dataID := "test-delete-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	group := "DEFAULT_GROUP"
	content := "to-be-deleted"

	_, err := configClient.PublishConfig(vo.ConfigParam{
		DataId:  dataID,
		Group:   group,
		Content: content,
	})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}

	ok, err := configClient.DeleteConfig(vo.ConfigParam{
		DataId: dataID,
		Group:  group,
	})
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !ok {
		t.Fatal("delete returned false")
	}
}

func TestNamingRegisterAndDiscover(t *testing.T) {
	serviceName := "test-service-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	group := "DEFAULT_GROUP"
	ip := "10.0.0.1"
	port := uint64(8080)

	ok, err := namingClient.RegisterInstance(vo.RegisterInstanceParam{
		Ip:          ip,
		Port:        port,
		ServiceName: serviceName,
		GroupName:   group,
		Weight:      1.0,
		Enable:      true,
		Healthy:     true,
		Ephemeral:   true,
		ClusterName: "DEFAULT",
	})
	if err != nil {
		t.Fatalf("register instance: %v", err)
	}
	if !ok {
		t.Fatal("register returned false")
	}

	instances, err := namingClient.SelectInstances(vo.SelectInstancesParam{
		ServiceName: serviceName,
		GroupName:   group,
		Clusters:    []string{"DEFAULT"},
		HealthyOnly: true,
	})
	if err != nil {
		t.Fatalf("select instances: %v", err)
	}
	if len(instances) == 0 {
		t.Fatal("no instances discovered")
	}
	found := false
	for _, inst := range instances {
		if inst.Ip == ip && inst.Port == port {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("instance %s:%d not found in %v", ip, port, instances)
	}
}

func TestNamingDeregister(t *testing.T) {
	serviceName := "test-deregister-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	group := "DEFAULT_GROUP"
	ip := "10.0.0.2"
	port := uint64(9090)

	_, err := namingClient.RegisterInstance(vo.RegisterInstanceParam{
		Ip:          ip,
		Port:        port,
		ServiceName: serviceName,
		GroupName:   group,
		Ephemeral:   true,
		ClusterName: "DEFAULT",
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}

	ok, err := namingClient.DeregisterInstance(vo.DeregisterInstanceParam{
		Ip:          ip,
		Port:        port,
		ServiceName: serviceName,
		GroupName:   group,
		Cluster:     "DEFAULT",
		Ephemeral:   true,
	})
	if err != nil {
		t.Fatalf("deregister: %v", err)
	}
	if !ok {
		t.Fatal("deregister returned false")
	}
}

func TestUnauthenticatedConfigRejected(t *testing.T) {
	url := "http://" + net.JoinHostPort(serverHost, strconv.Itoa(serverPort)) + "/v3/client/cs/config?dataId=denied&groupName=DEFAULT_GROUP"
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous status=%d", resp.StatusCode)
	}
}
