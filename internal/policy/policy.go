package policy

import (
	"regexp"
	"strings"
)

type Decision struct {
	Allowed          bool   `json:"allowed"`
	RequiresApproval bool   `json:"requires_approval"`
	Category         string `json:"category"`
	Reason           string `json:"reason"`
}

type Guard struct {
	protected []string
	critical  []*regexp.Regexp
	dangerous []*regexp.Regexp
}

func New(protected []string) *Guard {
	compile := func(xs []string) []*regexp.Regexp {
		out := make([]*regexp.Regexp, 0, len(xs))
		for _, x := range xs {
			out = append(out, regexp.MustCompile(x))
		}
		return out
	}
	return &Guard{
		protected: protected,
		critical: compile([]string{
			`(?i)\bsystemctl\s+(stop|disable|mask|restart)\s+ai-server-agent`,
			`(?i)\bpkill\b.*ai-server-agent`, `(?i)\bkillall\b.*ai-server-agent`,
			`(?i)\b(reboot|shutdown|poweroff|halt)\b`,
			`(?i)\b(iptables|ip6tables)\b.*(?:\s-F\b|\s-P\s+(?:INPUT|OUTPUT)\s+DROP\b)`,
			`(?i)\bnft\b.*\bflush\b`,
			`(?i)\bufw\s+(disable|reset|enable)\b`,
			`(?i)\bsystemctl\s+(stop|disable|restart)\s+(?:ssh|sshd|networking|NetworkManager|systemd-networkd)\b`,
			`(?i)\bip\s+(?:addr|route)\s+flush\b`,
			`(?i)\bip\s+link\s+set\b.*\bdown\b`,
			`(?i)\bnmcli\s+networking\s+off\b`,
			`(?i)\b(?:apt|apt-get)\s+(?:remove|purge)\b[^\n;&|]*(?:\bsystemd\b|\bbash\b)`,
		}),
		dangerous: compile([]string{
			`(?i)\brm\s+(-[^ ]*r[^ ]*f|-[^ ]*f[^ ]*r)\b`,
			// Common split/long-option spellings of rm -rf, not a shell parser.
			`(?i)\brm\s+(?:-r\s+-f|-f\s+-r|--recursive\s+--force|--force\s+--recursive)(?:\s|$)`,
			`(?i)\bmkfs(\.|\s)`, `(?i)\b(fdisk|parted|wipefs)\b`,
			`(?i)\bDROP\s+(DATABASE|SCHEMA|TABLE)\b`,
			`(?i)\bdocker\s+(system|volume)\s+prune\b`,
			`(?i)\buserdel\b`, `(?i)\bgroupdel\b`,
		}),
	}
}

// literalOutputCommand recognizes a deliberately small set of side-effect-free
// shell commands. Destructive words inside a plain echo/printf argument are
// DATA, not an operation. Reject any expansions, substitutions, redirections,
// pipelines, control operators or additional statements; ambiguous Bash stays
// subject to the ordinary approval checks (including bash -c and eval).
func literalOutputCommand(command string) bool {
	var args string
	var isPrintf bool
	for _, cmd := range []string{"printf", "echo"} {
		if strings.HasPrefix(command, cmd+" ") || strings.HasPrefix(command, cmd+"\t") {
			args = command[len(cmd):]
			isPrintf = cmd == "printf"
			break
		}
	}
	if args == "" || strings.ContainsAny(args, "\r\n") {
		return false
	}
	if isPrintf {
		// Unlike echo, printf can evaluate variable names (-v and %n) and
		// arithmetic arguments (%d), even inside single-quoted shell words.
		// Only recognize literal, output-only string formats. All other
		// printf forms retain the existing approval-policy evaluation.
		formatArg := strings.TrimLeft(args, " \t")
		formatOK := false
		for _, format := range []string{"'%s'", "'%s\\n'", "\"%s\"", "%s"} {
			if strings.HasPrefix(formatArg, format) &&
				(len(formatArg) == len(format) || formatArg[len(format)] == ' ' || formatArg[len(format)] == '\t') {
				formatOK = true
				break
			}
		}
		if !formatOK {
			return false
		}
	}
	var quote byte
	for i := 0; i < len(args); i++ {
		c := args[i]
		switch quote {
		case '\x27':
			if c == '\x27' {
				quote = 0
			}
		case '"':
			if c == '"' {
				quote = 0
			} else if c == '$' || c == '\x60' || c == '\\' {
				return false
			}
		default:
			switch c {
			case '\x27', '"':
				quote = c
			case ';', '&', '|', '>', '<', '$', '\x60', '\\', '(', ')':
				return false
			}
		}
	}
	return quote == 0
}

func (g *Guard) Evaluate(command string, root bool) Decision {
	s := strings.TrimSpace(command)
	if s == "" {
		return Decision{Allowed: false, Category: "invalid", Reason: "empty command"}
	}
	if !root {
		return Decision{Allowed: true, Category: "worker", Reason: "runs as the unprivileged worker user"}
	}
	if literalOutputCommand(s) {
		return Decision{Allowed: true, Category: "root", Reason: "literal text output does not execute the quoted operation"}
	}
	return g.evaluateRootRisk(s)
}

// EvaluateProgram applies the same advisory approval categories to literal
// program execution, including script/data supplied via stdin. A shell-style
// print-only exception is not applied to arbitrary executable paths. Known
// system print binaries handle their arguments as data without shell parsing.
func (g *Guard) EvaluateProgram(path string, args []string, input string, root bool) Decision {
	if path == "" {
		return Decision{Allowed: false, Category: "invalid", Reason: "empty executable"}
	}
	if !root {
		return Decision{Allowed: true, Category: "worker", Reason: "runs as the unprivileged worker user"}
	}
	switch path {
	case "/usr/bin/echo", "/bin/echo", "/usr/bin/printf", "/bin/printf":
		// These are external system binaries, not a caller-defined shell
		// function or an executable discovered in a project directory.
		return Decision{Allowed: true, Category: "root", Reason: "literal program output does not execute arguments"}
	}
	return g.evaluateRootRisk(path + " " + strings.Join(args, " ") + "\n" + input)
}

func (g *Guard) evaluateRootRisk(s string) Decision {
	for _, p := range g.protected {
		if p != "" && strings.Contains(s, p) {
			return Decision{Allowed: true, RequiresApproval: true, Category: "connection-risk", Reason: "command references an AI Server Agent protected resource"}
		}
	}
	for _, r := range g.critical {
		if r.MatchString(s) {
			return Decision{Allowed: true, RequiresApproval: true, Category: "connection-risk", Reason: "command can interrupt connectivity or the control plane"}
		}
	}
	for _, r := range g.dangerous {
		if r.MatchString(s) {
			return Decision{Allowed: true, RequiresApproval: true, Category: "destructive", Reason: "command contains a potentially destructive operation"}
		}
	}
	return Decision{Allowed: true, Category: "root", Reason: "privileged command allowed"}
}
