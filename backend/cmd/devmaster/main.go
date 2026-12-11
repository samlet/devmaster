package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	devmaster "github.com/xiaofeiwu/devmaster/backend/client"
)

var (
	cliVersion = "0.1.0-poc"
	cliCommit  = "dev"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

type usageError struct{ message string }

func (e usageError) Error() string { return e.message }

func run(args []string) int {
	cfg, err := loadSettings()
	if err != nil {
		fmt.Fprintln(os.Stderr, "devmaster:", err)
		return 1
	}
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		switch {
		case args[0] == "--help" || args[0] == "-h":
			printUsage()
			return 0
		case args[0] == "--json":
			cfg.Output = "json"
			args = args[1:]
		case args[0] == "--server":
			if len(args) < 2 {
				return fail(usageError{"--server requires a value"})
			}
			cfg.Server = args[1]
			args = args[2:]
		case strings.HasPrefix(args[0], "--server="):
			cfg.Server = strings.TrimPrefix(args[0], "--server=")
			args = args[1:]
		case args[0] == "--org":
			if len(args) < 2 {
				return fail(usageError{"--org requires a value"})
			}
			cfg.Org = args[1]
			args = args[2:]
		case strings.HasPrefix(args[0], "--org="):
			cfg.Org = strings.TrimPrefix(args[0], "--org=")
			args = args[1:]
		default:
			return fail(usageError{fmt.Sprintf("unknown global flag %q", args[0])})
		}
	}
	if len(args) == 0 {
		printUsage()
		return 2
	}
	ctx := context.Background()
	switch args[0] {
	case "auth":
		return runAuth(ctx, cfg, args[1:])
	case "work":
		return runWork(ctx, cfg, args[1:])
	case "agent":
		return runAgent(ctx, cfg, args[1:])
	case "product":
		return runProduct(ctx, cfg, args[1:])
	case "sprint":
		return runSprint(ctx, cfg, args[1:])
	case "versions":
		return runVersion(ctx, cfg, args[1:])
	case "operations", "submit", "status":
		return runContractCommand(ctx, cfg, args)
	case "version":
		fmt.Printf("devmaster %s (%s)\n", cliVersion, cliCommit)
		return 0
	case "help":
		printUsage()
		return 0
	default:
		return fail(usageError{fmt.Sprintf("unknown command %q", args[0])})
	}
}

func printUsage() {
	fmt.Print(`devmaster - devmaster CLI

用法:
  devmaster [--server ADDR] [--org CODE] [--json] <command>

命令:
  auth login|status|logout
  work list|get|create|assign|transition|comment|log|search
  product list
  sprint list --product UUID
  versions list --product UUID
  agent claim|renew|release|runs|run
  operations                        列出契约形写操作
  submit --op OP --file F --key K   确认门不带 --yes（退出 6，零请求零凭据）
  status --op OP --key K            按幂等键回查一次写
  version

认证:
  DEVMASTER_TOKEN                     直接使用 access token
  DEVMASTER_CLIENT_ID/SECRET/TOKEN_URL  client_credentials
  devmaster auth login                 device authorization grant
`)
}

func newClient(ctx context.Context, cfg settings) (*devmaster.Client, error) {
	tokens, err := authTokenSource(ctx, cfg)
	if err != nil {
		return nil, authError{err}
	}
	return devmaster.New(devmaster.Config{
		Address:          cfg.Server,
		TokenSource:      tokens,
		OrganizationCode: cfg.Org,
	})
}

type authError struct{ err error }

func (e authError) Error() string { return e.err.Error() }

func fail(err error) int {
	if err == nil {
		return 0
	}
	fmt.Fprintln(os.Stderr, "devmaster:", err)
	var usage usageError
	if errors.As(err, &usage) {
		return 2
	}
	var auth authError
	if errors.As(err, &auth) {
		return 3
	}
	var sdkErr *devmaster.Error
	if errors.As(err, &sdkErr) {
		switch sdkErr.Code {
		case devmaster.CodeUnauthenticated:
			return 3
		case devmaster.CodePermission:
			return 4
		case devmaster.CodeConflict:
			return 5
		case devmaster.CodeNotFound:
			return 6
		case devmaster.CodeRetryable:
			return 7
		case devmaster.CodeInvalid:
			return 2
		}
	}
	return 1
}

func runAuth(ctx context.Context, cfg settings, args []string) int {
	if len(args) == 0 {
		return fail(usageError{"auth requires login|status|logout"})
	}
	switch args[0] {
	case "login":
		fs := newFlagSet("auth login")
		issuer := fs.String("issuer", cfg.Issuer, "OIDC issuer")
		clientID := fs.String("client-id", cfg.ClientID, "public client id")
		org := fs.String("org", cfg.Org, "organization alias")
		if err := fs.Parse(args[1:]); err != nil {
			return fail(usageError{err.Error()})
		}
		cfg.Issuer, cfg.ClientID = *issuer, *clientID
		if err := login(ctx, cfg, *org); err != nil {
			return fail(err)
		}
		return 0
	case "status":
		if err := authStatus(); err != nil {
			return fail(authError{err})
		}
		return 0
	case "logout":
		if err := authLogout(); err != nil {
			return fail(err)
		}
		return 0
	default:
		return fail(usageError{fmt.Sprintf("unknown auth command %q", args[0])})
	}
}
