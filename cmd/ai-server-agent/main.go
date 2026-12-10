package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"

	"github.com/ach1992/ai-server-agent/internal/cachemaintenance"
	"github.com/ach1992/ai-server-agent/internal/config"
	"github.com/ach1992/ai-server-agent/internal/credential"
	"github.com/ach1992/ai-server-agent/internal/executor"
	mcpserver "github.com/ach1992/ai-server-agent/internal/mcp"
	"github.com/ach1992/ai-server-agent/internal/systemexec"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "optional-adapter" {
		os.Exit(systemexec.RunOptionalAdapter(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "cache" {
		os.Exit(cachemaintenance.Run(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "scratch" {
		os.Exit(cachemaintenance.RunScratch(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "local-mcp-worker" {
		os.Exit(executor.RunLocalMCPWorker(os.Stdin, os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "job-runner" {
		os.Exit(executor.RunJobHelper(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "shell-dap-helper" {
		os.Exit(executor.RunShellDAPHelper())
	}
	if len(os.Args) > 1 && os.Args[1] == "workspace-helper" {
		os.Exit(executor.RunWorkspaceFileHelper())
	}

	cfgPath := flag.String("config", "/etc/ai-server-agent/config.json", "config path")
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "Usage: ai-server-agent [-config PATH] COMMAND")
		fmt.Fprintln(flag.CommandLine.Output(), "Worker: cache --help (Go cache and maintenance), scratch --help (disposable work output).")
		fmt.Fprintln(flag.CommandLine.Output(), "Optional adapter management: optional-adapter --help.")
		fmt.Fprintln(flag.CommandLine.Output(), "Operator: runtime-settings, print-config, validate-config; service-access --help (local operator; use protected credential references through MCP).")
		fmt.Fprintln(flag.CommandLine.Output(), "Host lifecycle: ai-server-agent-manage help. serve/executor are service entrypoints, not ordinary worker tasks.")
		flag.PrintDefaults()
	}
	flag.Parse()
	args := flag.Args()
	if len(args) == 0 {
		flag.Usage()
		os.Exit(2)
	}
	if len(args) == 2 && args[0] == "service-access" && (args[1] == "--help" || args[1] == "-h" || args[1] == "help") {
		printServiceCredentialHelp(os.Stdout)
		return
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fatal(err.Error())
	}
	switch args[0] {
	case "service-access":
		if len(args) > 1 && args[1] == "reveal" {
			err = revealServiceCredential(cfg, args[2:])
		} else {
			err = enrollServiceCredential(cfg, args[1:])
		}
		if err != nil {
			fatal(err.Error())
		}
	case "serve":
		if cfg.TLSConfigured() {
			err = mcpserver.ServeTLS(cfg)
		} else {
			err = mcpserver.Serve(cfg)
		}
		if err != nil {
			log.Fatal(err)
		}
	case "executor":
		b, err := os.ReadFile(cfg.ExecutorToken)
		if err != nil {
			log.Fatal(err)
		}
		s, err := executor.NewServer(cfg, strings.TrimSpace(string(b)), mcpserver.ImplementationVersion())
		if err != nil {
			log.Fatal(err)
		}
		if err := s.Serve(); err != nil {
			log.Fatal(err)
		}
	case "print-config":
		fmt.Printf("%+v\n", cfg)
	case "validate-config":
		fmt.Println("config valid")
	case "job-plan-storage-contract":
		fmt.Println("job-plan-storage-v1")
	case "validate-legacy-job-plan-storage":
		if err := executor.ValidateLegacyJobPlanStorage(cfg); err != nil {
			fatal("Legacy plan storage incompatible: " + err.Error())
		}
		fmt.Println("legacy plan rollback preflight passed; preserve needed plan receipts before switching")
	case "job-storage-contract":
		fmt.Println("job-storage-capacity-v1")
	case "validate-legacy-job-storage":
		if err := executor.ValidateLegacyJobStorage(cfg); err != nil {
			fatal("Legacy job storage incompatible: " + err.Error())
		}
		fmt.Println("legacy job storage compatible")
	case "validate-credential-store":
		// Read-only binary-specific preflight; an optional explicit path
		// validates a staged, root-owned replacement before committing it.
		if len(args) > 2 {
			fatal("validate-credential-store accepts at most one candidate store path")
		}
		path := cfg.CredentialStoreFile
		if len(args) == 2 {
			if path == "" {
				fatal("cannot override an absent named credential source")
			}
			path = args[1]
		}
		if path != "" {
			if _, err := credential.Load(path); err != nil {
				fatal("MCP credential store is incompatible with the target Agent: " + err.Error())
			}
		}
		fmt.Println("MCP credential source valid")
	case "runtime-settings":
		settings := cfg.EffectiveRuntime()
		values := make(map[string]int)
		encoded, err := json.Marshal(settings)
		if err != nil {
			fatal(err.Error())
		}
		if err := json.Unmarshal(encoded, &values); err != nil {
			fatal(err.Error())
		}
		width := runtimeSettingsOutputWidth()
		for i, spec := range config.RuntimeSettingSpecs() {
			if i > 0 {
				fmt.Println()
			}
			printRuntimeSetting(spec, values[spec.Key], width)
		}
	default:
		fatal("unknown command")
	}
}

func runtimeSettingsOutputWidth() int {
	width := 96
	if raw := strings.TrimSpace(os.Getenv("COLUMNS")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			width = parsed
		}
	}
	if width < 60 {
		return 60
	}
	if width > 100 {
		return 100
	}
	return width
}

func printRuntimeSetting(spec config.RuntimeSettingSpec, value, width int) {
	// Keep the first line backward-compatible for simple operator greps while
	// moving explanatory metadata onto short, visually grouped lines.
	fmt.Printf("%s=%d %s\n", spec.Key, value, spec.Unit)
	fmt.Printf("  Default : %d %s\n", spec.Default, spec.Unit)
	fmt.Printf("  Range   : %d..%d %s\n", spec.Minimum, spec.Maximum, spec.Unit)
	fmt.Println("  Applies : Agent + Executor restart required")
	printWrappedField("  Purpose : ", spec.Description, width)
}

func printWrappedField(prefix, text string, width int) {
	words := strings.Fields(text)
	if len(words) == 0 {
		fmt.Println(prefix)
		return
	}
	if width <= len(prefix) {
		width = len(prefix) + 1
	}
	continuation := strings.Repeat(" ", len(prefix))
	line := prefix
	for _, word := range words {
		separator := ""
		if len(line) > len(prefix) {
			separator = " "
		}
		if len(line) > len(prefix) && len(line)+len(separator)+len(word) > width {
			fmt.Println(line)
			line = continuation + word
			continue
		}
		line += separator + word
	}
	fmt.Println(line)
}

func fatal(s string) {
	fmt.Fprintln(os.Stderr, s)
	os.Exit(2)
}
