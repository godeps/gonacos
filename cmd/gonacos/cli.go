package main

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/godeps/gonacos/pkg/app"
	"github.com/godeps/gonacos/pkg/client"
	"github.com/godeps/gonacos/pkg/server"
)

const usage = `Usage:
  gonacos version
  gonacos serve [flags] [address]
  gonacos config get [flags]
  gonacos config publish [flags] --file path
  gonacos config delete [flags]
  gonacos run [flags] -- command [arguments...]

Client settings: GONACOS_SERVER, GONACOS_NAMESPACE, GONACOS_GROUP,
GONACOS_USERNAME, GONACOS_PASSWORD, GONACOS_TOKEN.
Use a command's --help for its flags. Credentials are never saved by the CLI.
`

func runCLI(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if len(args) == 0 {
		_, _ = io.WriteString(stdout, usage)
		return 0, nil
	}
	var err error
	switch args[0] {
	case "help", "--help", "-h":
		_, _ = io.WriteString(stdout, usage)
		return 0, nil
	case "version":
		_, err = fmt.Fprintln(stdout, app.Version)
	case "serve":
		err = serveCommand(ctx, args[1:], stderr)
	case "config":
		err = configCommand(ctx, args[1:], stdin, stdout, stderr)
	case "run":
		return runCommand(ctx, args[1:], stdin, stdout, stderr)
	default:
		return 2, errors.New("unknown command; run gonacos --help")
	}
	if errors.Is(err, flag.ErrHelp) {
		return 0, nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

func serveCommand(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("gonacos serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	allowAnonymous := fs.Bool("allow-anonymous", false, "allow anonymous development access")
	adminPasswordFile := fs.String("admin-password-file", "", "file containing the initial administrator password")
	authSecretFile := fs.String("auth-secret-file", "", "file containing a stable token signing secret")
	snapshotKeyFile := fs.String("snapshot-key-file", "", "file containing a base64-encoded 32-byte snapshot encryption key")
	dataDir := fs.String("data-dir", "", "standalone data directory (otherwise GONACOS_DATA_DIR)")
	grpcAddr := fs.String("grpc-addr", "", "gRPC listen address (otherwise HTTP port + 1000)")
	addr := ":8848"
	hasLeadingAddr := false
	// Keep the original `serve :8848` form, including flags after the address.
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		addr, args = args[0], args[1:]
		hasLeadingAddr = true
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 1 || (hasLeadingAddr && fs.NArg() != 0) {
		return errors.New("serve accepts one listen address")
	}
	if fs.NArg() == 1 {
		addr = fs.Arg(0)
	}
	opts := []server.Option{
		server.WithAddr(addr), server.WithRoot("."),
		server.WithAuthRequired(!*allowAnonymous), server.WithStrictSnapshot(true),
	}
	if *dataDir != "" {
		opts = append(opts, server.WithDataDir(*dataDir))
	}
	if *grpcAddr != "" {
		opts = append(opts, server.WithGRPCAddr(*grpcAddr))
	}
	if *adminPasswordFile != "" {
		password, err := readCredentialFile(*adminPasswordFile)
		if err != nil {
			return fmt.Errorf("read administrator password: %w", err)
		}
		opts = append(opts, server.WithAdminPassword(password))
	}
	if *authSecretFile != "" {
		secret, err := readCredentialFile(*authSecretFile)
		if err != nil {
			return fmt.Errorf("read signing secret: %w", err)
		}
		opts = append(opts, server.WithAuthSecret(secret))
	}
	if *snapshotKeyFile != "" {
		value, err := readCredentialFile(*snapshotKeyFile)
		if err != nil {
			return fmt.Errorf("read snapshot key: %w", err)
		}
		key, err := base64.StdEncoding.Strict().DecodeString(value)
		if err != nil || len(key) != 32 {
			return errors.New("snapshot key must be base64 encoding of exactly 32 bytes")
		}
		opts = append(opts, server.WithSnapshotEncryptionKey(key))
	}
	srv, err := server.New(opts...)
	if err != nil {
		return err
	}
	stopReopen := installSIGHUPReopen(ctx, srv, stderr)
	defer stopReopen()
	return srv.Start(ctx)
}

type connectionFlags struct {
	serverURL, namespace, group, dataID, username string
	passwordFile, tokenFile                       string
	timeout                                       time.Duration
}

func addConnectionFlags(fs *flag.FlagSet) *connectionFlags {
	c := &connectionFlags{}
	fs.StringVar(&c.serverURL, "server", envDefault("GONACOS_SERVER", "http://127.0.0.1:8848"), "GoNacos base URL")
	fs.StringVar(&c.namespace, "namespace", envDefault("GONACOS_NAMESPACE", "public"), "namespace/environment ID")
	fs.StringVar(&c.group, "group", envDefault("GONACOS_GROUP", "DEFAULT_GROUP"), "configuration group/project")
	fs.StringVar(&c.dataID, "data-id", "", "configuration Data ID (required)")
	fs.StringVar(&c.username, "username", os.Getenv("GONACOS_USERNAME"), "login username")
	fs.StringVar(&c.passwordFile, "password-file", "", "password file; otherwise GONACOS_PASSWORD")
	fs.StringVar(&c.tokenFile, "token-file", "", "access-token file; otherwise GONACOS_TOKEN")
	fs.DurationVar(&c.timeout, "timeout", 10*time.Second, "HTTP request timeout")
	return c
}

func (c *connectionFlags) connect() (*client.Client, client.ConfigKey, error) {
	key := client.ConfigKey{NamespaceID: c.namespace, GroupName: c.group, DataID: c.dataID}
	if strings.TrimSpace(c.dataID) == "" {
		return nil, key, errors.New("--data-id is required")
	}
	if c.timeout <= 0 {
		return nil, key, errors.New("--timeout must be positive")
	}
	if c.passwordFile != "" && c.tokenFile != "" {
		return nil, key, errors.New("choose --password-file or --token-file")
	}
	username, password, token := c.username, os.Getenv("GONACOS_PASSWORD"), os.Getenv("GONACOS_TOKEN")
	var err error
	if c.passwordFile != "" {
		token = ""
		password, err = readCredentialFile(c.passwordFile)
		if err != nil {
			return nil, key, fmt.Errorf("read password: %w", err)
		}
	}
	if c.tokenFile != "" {
		token, err = readCredentialFile(c.tokenFile)
		if err != nil {
			return nil, key, fmt.Errorf("read token: %w", err)
		}
	}
	// Explicit credential files override environment defaults. Otherwise a
	// token takes precedence over a possibly stale inherited login password.
	if token != "" {
		username, password = "", ""
	}
	cl, err := client.New(client.Options{
		ServerURL: c.serverURL, Username: username, Password: password,
		Token: token, Timeout: c.timeout,
	})
	return cl, key, err
}

func configCommand(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("config requires get, publish, or delete")
	}
	action := args[0]
	if action != "get" && action != "publish" && action != "delete" {
		return errors.New("unknown config command; use get, publish, or delete")
	}
	fs := flag.NewFlagSet("gonacos config "+action, flag.ContinueOnError)
	fs.SetOutput(stderr)
	c := addConnectionFlags(fs)
	var file, contentType, output string
	if action == "publish" {
		fs.StringVar(&file, "file", "", "configuration file, or - to read stdin")
		fs.StringVar(&contentType, "type", "text", "stored content type (json, yaml, text, etc.)")
	}
	if action == "get" {
		fs.StringVar(&output, "out", "", "write to a private file instead of stdout")
	}
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	cl, key, err := c.connect()
	if err != nil {
		return err
	}
	switch action {
	case "get":
		cfg, err := cl.Get(ctx, key)
		if err != nil {
			return err
		}
		if output != "" {
			return writePrivateFile(output, []byte(cfg.Content))
		}
		_, err = io.WriteString(stdout, cfg.Content)
		return err
	case "publish":
		if file == "" {
			return errors.New("--file is required (use - for stdin)")
		}
		var input io.Reader = stdin
		if file != "-" {
			f, err := os.Open(file)
			if err != nil {
				return fmt.Errorf("open configuration file: %w", err)
			}
			defer f.Close()
			input = f
		}
		const maxConfigBytes = 10 << 20
		content, err := io.ReadAll(io.LimitReader(input, maxConfigBytes+1))
		if err != nil {
			return errors.New("read configuration file failed")
		}
		if len(content) > maxConfigBytes {
			return errors.New("configuration exceeds 10 MiB")
		}
		if err := cl.Publish(ctx, client.Config{Key: key, Content: string(content), Type: contentType}); err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, "Configuration published.")
		return err
	case "delete":
		if err := cl.Delete(ctx, key); err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, "Configuration deleted.")
		return err
	}
	return nil
}

func runCommand(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	delimiter := -1
	for i, arg := range args {
		if arg == "--" {
			delimiter = i
			break
		}
	}
	if delimiter < 0 || delimiter == len(args)-1 {
		// Let --help remain useful without a child command.
		if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
			_, _ = io.WriteString(stdout, "Usage: gonacos run --data-id NAME [--format json|yaml|dotenv] [--prefer-local] -- command [arguments...]\n")
			return 0, nil
		}
		return 2, errors.New("run requires -- followed by a command")
	}
	fs := flag.NewFlagSet("gonacos run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	c := addConnectionFlags(fs)
	format := fs.String("format", "", "json, yaml, or dotenv; defaults to config type or file extension")
	preferLocal := fs.Bool("prefer-local", false, "keep existing environment values when names overlap")
	if err := fs.Parse(args[:delimiter]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, nil
		}
		return 2, err
	}
	if fs.NArg() != 0 {
		return 2, errors.New("unexpected arguments before --")
	}
	cl, key, err := c.connect()
	if err != nil {
		return 1, err
	}
	cfg, err := cl.Get(ctx, key)
	if err != nil {
		return 1, err
	}
	resolvedFormat := *format
	if resolvedFormat == "" {
		resolvedFormat = environmentFormat(cfg.Type, key.DataID)
	}
	values, err := client.ParseEnvironment(cfg.Content, resolvedFormat)
	if err != nil {
		return 1, fmt.Errorf("invalid environment configuration: %w", err)
	}
	env, err := client.MergeEnvironment(childBaseEnvironment(os.Environ()), values, *preferLocal)
	if err != nil {
		return 1, err
	}
	command := args[delimiter+1:]
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr, cmd.Env = stdin, stdout, stderr, env
	return runChildProcess(ctx, cmd)
}

func environmentFormat(contentType, dataID string) string {
	switch strings.ToLower(contentType) {
	case "json", "yaml", "yml", "dotenv", "env":
		return strings.ToLower(contentType)
	}
	switch strings.ToLower(filepath.Ext(dataID)) {
	case ".json":
		return "json"
	case ".yaml", ".yml":
		return "yaml"
	case ".env":
		return "dotenv"
	}
	return ""
}

func childBaseEnvironment(base []string) []string {
	out := make([]string, 0, len(base))
	for _, entry := range base {
		name, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		switch strings.ToUpper(name) {
		case "GONACOS_TOKEN", "GONACOS_PASSWORD", "GONACOS_ADMIN_PASSWORD",
			"GONACOS_AUTH_SECRET", "GONACOS_SNAPSHOT_ENCRYPTION_KEY", "GONACOS_SNAPSHOT_HMAC_KEY":
			continue
		}
		out = append(out, entry)
	}
	return out
}

func readCredentialFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", errors.New("credential file could not be opened")
	}
	defer f.Close()
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit {
		return "", errors.New("credential file could not be read or exceeds 64 KiB")
	}
	value := strings.TrimRight(string(data), "\r\n")
	if value == "" || strings.ContainsAny(value, "\x00\r\n") {
		return "", errors.New("credential file must contain one non-empty line")
	}
	return value, nil
}

func writePrivateFile(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".gonacos-config-*")
	if err != nil {
		return fmt.Errorf("create output file: %w", err)
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write output file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync output file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close output file: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("replace output file: %w", err)
	}
	return nil
}

func envDefault(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
