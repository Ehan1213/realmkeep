package doctor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"github.com/Ehan1213/realmkeep/internal/core"
)

// CmdFunc executes an external command and returns stdout, stderr, exit code, and error.
type CmdFunc func(ctx context.Context, name string, args ...string) (stdout, stderr []byte, exitCode int, err error)

func defaultCmdFunc(ctx context.Context, name string, args ...string) ([]byte, []byte, int, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	return stdout.Bytes(), stderr.Bytes(), exitCode, err
}

// UFWFirewall implements core.Firewall by wrapping ufw and iptables via an injectable CmdFunc.
type UFWFirewall struct {
	CmdFunc CmdFunc
}

// Compile-time check that UFWFirewall implements core.Firewall.
var _ core.Firewall = (*UFWFirewall)(nil)

func (u *UFWFirewall) runCmd(ctx context.Context, name string, args ...string) ([]byte, []byte, int, error) {
	fn := u.CmdFunc
	if fn == nil {
		fn = defaultCmdFunc
	}
	return fn(ctx, name, args...)
}

// AllowPort adds a UFW allow rule for the specified port/protocol.
func (u *UFWFirewall) AllowPort(ctx context.Context, rule core.PortRule) error {
	return u.applyPortRule(ctx, "allow", rule)
}

// DenyPort adds a UFW deny rule for the specified port/protocol.
func (u *UFWFirewall) DenyPort(ctx context.Context, rule core.PortRule) error {
	return u.applyPortRule(ctx, "deny", rule)
}

func (u *UFWFirewall) applyPortRule(ctx context.Context, action string, rule core.PortRule) error {
	if rule.Port <= 0 || rule.Port > 65535 {
		return fmt.Errorf("%w: port %d out of range [1,65535]", core.ErrInvalidInput, rule.Port)
	}
	proto := strings.ToLower(strings.TrimSpace(rule.Protocol))
	if proto == "" {
		proto = "tcp"
	}
	if proto != "tcp" && proto != "udp" {
		return fmt.Errorf("%w: unsupported protocol %q", core.ErrInvalidInput, rule.Protocol)
	}

	var args []string
	from := strings.TrimSpace(rule.From)
	if from != "" && !strings.EqualFold(from, "any") {
		args = []string{action, "from", from, "to", "any", "port", strconv.Itoa(rule.Port), "proto", proto}
	} else {
		args = []string{action, fmt.Sprintf("%d/%s", rule.Port, proto)}
	}
	if comment := strings.TrimSpace(rule.Comment); comment != "" {
		args = append(args, "comment", comment)
	}

	stdout, stderr, exitCode, err := u.runCmd(ctx, "ufw", args...)
	if err != nil || exitCode != 0 {
		msg := strings.TrimSpace(string(stderr))
		if msg == "" {
			msg = strings.TrimSpace(string(stdout))
		}
		if err != nil {
			return fmt.Errorf("ufw %s %d/%s failed (exit %d): %w (%s)", action, rule.Port, proto, exitCode, err, msg)
		}
		return fmt.Errorf("ufw %s %d/%s failed (exit %d): %s", action, rule.Port, proto, exitCode, msg)
	}
	return nil
}

// ListRules runs `ufw status numbered` and parses configured port rules.
func (u *UFWFirewall) ListRules(ctx context.Context) ([]core.PortRule, error) {
	stdout, stderr, exitCode, err := u.runCmd(ctx, "ufw", "status", "numbered")
	if err != nil || exitCode != 0 {
		msg := strings.TrimSpace(string(stderr))
		if msg == "" {
			msg = strings.TrimSpace(string(stdout))
		}
		if err != nil {
			return nil, fmt.Errorf("ufw status numbered failed (exit %d): %w (%s)", exitCode, err, msg)
		}
		return nil, fmt.Errorf("ufw status numbered failed (exit %d): %s", exitCode, msg)
	}

	return parseUFWRules(string(stdout)), nil
}

func parseUFWRules(output string) []core.PortRule {
	var rules []core.PortRule
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "status:") ||
			strings.HasPrefix(lower, "to ") ||
			strings.HasPrefix(line, "--") {
			continue
		}

		// Strip leading numbered prefix like "[ 1]" or "[12]".
		if strings.HasPrefix(line, "[") {
			if idx := strings.Index(line, "]"); idx != -1 {
				line = strings.TrimSpace(line[idx+1:])
			}
		}

		// Extract optional trailing comment "# ...".
		var comment string
		if idx := strings.Index(line, "#"); idx != -1 {
			comment = strings.TrimSpace(line[idx+1:])
			line = strings.TrimSpace(line[:idx])
		}

		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}

		actionIdx := -1
		var action string
		for i, f := range fields {
			switch strings.ToUpper(f) {
			case "ALLOW":
				actionIdx = i
				action = "allow"
			case "DENY", "REJECT":
				actionIdx = i
				action = "deny"
			case "LIMIT":
				actionIdx = i
				action = "limit"
			}
			if actionIdx != -1 {
				break
			}
		}
		if actionIdx <= 0 {
			continue
		}

		toToken := fields[0]
		portStr, proto, ok := strings.Cut(toToken, "/")
		if !ok {
			portStr = toToken
			proto = "tcp"
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port <= 0 || port > 65535 {
			continue
		}
		proto = strings.ToLower(proto)
		if proto != "tcp" && proto != "udp" {
			continue
		}

		fromIdx := actionIdx + 1
		if fromIdx < len(fields) {
			dir := strings.ToUpper(fields[fromIdx])
			if dir == "IN" || dir == "OUT" || dir == "FWD" {
				fromIdx++
			}
		}

		from := "any"
		if fromIdx < len(fields) {
			fromTokens := fields[fromIdx:]
			joined := strings.Join(fromTokens, " ")
			if strings.EqualFold(joined, "Anywhere") || strings.EqualFold(joined, "Anywhere (v6)") {
				from = "any"
			} else {
				from = strings.TrimSpace(strings.TrimSuffix(joined, "(v6)"))
			}
		}

		rules = append(rules, core.PortRule{
			Port:     port,
			Protocol: proto,
			Action:   action,
			From:     from,
			Comment:  comment,
		})
	}
	return rules
}

// VerifyDockerUserChain checks that UFW is active and the iptables DOCKER-USER chain
// exists with non-trivial isolation rules so Docker containers do not bypass UFW.
func (u *UFWFirewall) VerifyDockerUserChain(ctx context.Context) (*core.FirewallCheck, error) {
	check := &core.FirewallCheck{}

	ufwOut, ufwErrOut, ufwExit, ufwErr := u.runCmd(ctx, "ufw", "status")
	if ufwErr != nil || ufwExit != 0 {
		msg := strings.TrimSpace(string(ufwErrOut))
		if msg == "" {
			msg = strings.TrimSpace(string(ufwOut))
		}
		if ufwErr != nil && msg == "" {
			msg = ufwErr.Error()
		}
		check.Issues = append(check.Issues, fmt.Sprintf("unable to verify UFW status: %s", msg))
	} else {
		check.UFWActive = isUFWActive(string(ufwOut))
		if !check.UFWActive {
			check.Issues = append(check.Issues, "UFW firewall is inactive")
		}
	}

	iptCommands := [][]string{
		{"-S", "DOCKER-USER"},
		{"-L", "DOCKER-USER", "-n", "-v"},
		{"-L", "DOCKER-USER", "-n"},
	}
	var iptOut []byte
	var iptErrOut []byte
	var iptExit int
	var iptErr error
	var succeeded bool

	for _, args := range iptCommands {
		out, errOut, exitCode, err := u.runCmd(ctx, "iptables", args...)
		if err == nil && exitCode == 0 {
			iptOut = out
			succeeded = true
			break
		}
		if iptErr == nil && len(iptErrOut) == 0 && iptExit == 0 {
			iptOut = out
			iptErrOut = errOut
			iptExit = exitCode
			iptErr = err
		}
		if strings.Contains(strings.ToLower(string(errOut)), "no chain") {
			break
		}
	}

	if !succeeded {
		msg := strings.TrimSpace(string(iptErrOut))
		if msg == "" {
			msg = strings.TrimSpace(string(iptOut))
		}
		if iptErr != nil && msg == "" {
			msg = iptErr.Error()
		}
		check.Issues = append(check.Issues, fmt.Sprintf("DOCKER-USER iptables chain is missing or unreadable: %s", msg))
		return check, nil
	}

	exists, hasIsolation, reason := inspectDockerUserOutput(string(iptOut))
	check.DockerUserExists = exists
	if !exists {
		check.Issues = append(check.Issues, "DOCKER-USER iptables chain was not found in iptables output")
	} else if !hasIsolation {
		check.Issues = append(check.Issues, reason)
	}

	return check, nil
}

func isUFWActive(output string) bool {
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(strings.ToLower(trimmed), "status:") {
			statusVal := strings.TrimSpace(trimmed[len("status:"):])
			return strings.EqualFold(statusVal, "active")
		}
	}
	return false
}

type dockerUserRule struct {
	target         string
	isBareCatchAll bool
}

func inspectDockerUserOutput(output string) (exists bool, hasIsolation bool, reason string) {
	hasListHeader := false
	hasSaveLines := false

	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "Chain DOCKER-USER") {
			hasListHeader = true
			break
		}
		if line == "-N DOCKER-USER" || strings.HasPrefix(line, "-N DOCKER-USER ") ||
			strings.HasPrefix(line, "-A DOCKER-USER ") || strings.HasPrefix(line, "-P DOCKER-USER ") {
			hasSaveLines = true
		}
	}

	if hasListHeader {
		return inspectDockerUserListOutput(output)
	}
	if hasSaveLines {
		return inspectDockerUserSaveOutput(output)
	}
	return false, false, "DOCKER-USER chain not present"
}

func inspectDockerUserSaveOutput(output string) (exists bool, hasIsolation bool, reason string) {
	var rules []dockerUserRule
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if line == "-N DOCKER-USER" || strings.HasPrefix(line, "-N DOCKER-USER ") || strings.HasPrefix(line, "-P DOCKER-USER ") {
			exists = true
			continue
		}
		if strings.HasPrefix(line, "-A DOCKER-USER ") {
			exists = true
			if rule, ok := parseIptablesSaveRule(line); ok {
				rules = append(rules, rule)
			}
		}
	}

	if !exists {
		return false, false, "DOCKER-USER chain not present"
	}
	return evaluateDockerUserRules(rules)
}

func inspectDockerUserListOutput(output string) (exists bool, hasIsolation bool, reason string) {
	inChain := false
	seenHeader := false
	verbose := false
	var rules []dockerUserRule

	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "Chain DOCKER-USER") {
			exists = true
			inChain = true
			seenHeader = false
			verbose = false
			continue
		}
		if strings.HasPrefix(line, "Chain ") {
			if inChain {
				break
			}
			continue
		}
		if !inChain {
			continue
		}
		if !seenHeader {
			lower := strings.ToLower(line)
			if strings.HasPrefix(lower, "pkts") {
				seenHeader = true
				verbose = true
				continue
			}
			if strings.HasPrefix(lower, "target") {
				seenHeader = true
				verbose = false
				continue
			}
		}
		if rule, ok := parseIptablesListRule(line, verbose); ok {
			rules = append(rules, rule)
		}
	}

	if !exists {
		return false, false, "DOCKER-USER chain not present"
	}
	return evaluateDockerUserRules(rules)
}

func evaluateDockerUserRules(rules []dockerUserRule) (exists bool, hasIsolation bool, reason string) {
	if len(rules) == 0 {
		return true, false, "DOCKER-USER chain has no rules"
	}

	for _, rule := range rules {
		if isEnforcementTarget(rule.target) {
			return true, true, ""
		}
		if rule.target == "RETURN" && rule.isBareCatchAll {
			return true, false, "DOCKER-USER chain has a bare catch-all RETURN rule before any DROP/REJECT/UFW enforcement rule"
		}
	}

	return true, false, "DOCKER-USER chain has no DROP, REJECT, or UFW enforcement rule"
}

func isEnforcementTarget(target string) bool {
	t := strings.ToUpper(strings.TrimSpace(target))
	return t == "DROP" || t == "REJECT" || strings.HasPrefix(t, "UFW-")
}

func parseIptablesSaveRule(line string) (dockerUserRule, bool) {
	tokens := splitRuleTokens(line)
	if len(tokens) < 2 || tokens[0] != "-A" || tokens[1] != "DOCKER-USER" {
		return dockerUserRule{}, false
	}

	args := tokens[2:]
	var target string
	hasMatch := false

	for i := 0; i < len(args); i++ {
		tok := args[i]
		switch tok {
		case "-j", "--jump", "-g", "--goto":
			if i+1 < len(args) {
				target = strings.ToUpper(args[i+1])
				i++
			}
		case "-c", "--set-counters":
			i += 2
		case "-m", "--match":
			if i+1 < len(args) {
				mod := strings.ToLower(args[i+1])
				i++
				if mod == "comment" {
					continue
				}
				hasMatch = true
			}
		case "--comment":
			i++
		case "-s", "--source", "--src", "-d", "--destination", "--dst":
			if i+1 < len(args) {
				val := args[i+1]
				i++
				if !isWildcardAddr(val) {
					hasMatch = true
				}
			}
		case "-p", "--protocol", "--proto":
			if i+1 < len(args) {
				val := strings.ToLower(args[i+1])
				i++
				if val != "all" && val != "0" {
					hasMatch = true
				}
			}
		case "-i", "--in-interface", "-o", "--out-interface":
			if i+1 < len(args) {
				val := args[i+1]
				i++
				if val != "+" && val != "*" {
					hasMatch = true
				}
			}
		default:
			hasMatch = true
		}
	}

	if target == "" {
		return dockerUserRule{}, false
	}
	return dockerUserRule{
		target:         target,
		isBareCatchAll: !hasMatch,
	}, true
}

func parseIptablesListRule(line string, verbose bool) (dockerUserRule, bool) {
	fields := strings.Fields(line)
	if verbose {
		if len(fields) < 9 {
			return dockerUserRule{}, false
		}
		target := strings.ToUpper(fields[2])
		prot := strings.ToLower(fields[3])
		opt := fields[4]
		inIf := fields[5]
		outIf := fields[6]
		src := fields[7]
		dst := fields[8]
		extra := stripCComments(strings.Join(fields[9:], " "))
		hasMatch := (prot != "all" && prot != "0") ||
			(opt != "--" && opt != "") ||
			(inIf != "*" && !strings.EqualFold(inIf, "any")) ||
			(outIf != "*" && !strings.EqualFold(outIf, "any")) ||
			!isWildcardAddr(src) ||
			!isWildcardAddr(dst) ||
			extra != ""
		return dockerUserRule{
			target:         target,
			isBareCatchAll: !hasMatch,
		}, true
	}

	if len(fields) < 5 {
		return dockerUserRule{}, false
	}
	target := strings.ToUpper(fields[0])
	prot := strings.ToLower(fields[1])
	opt := fields[2]
	src := fields[3]
	dst := fields[4]
	extra := stripCComments(strings.Join(fields[5:], " "))
	hasMatch := (prot != "all" && prot != "0") ||
		(opt != "--" && opt != "") ||
		!isWildcardAddr(src) ||
		!isWildcardAddr(dst) ||
		extra != ""
	return dockerUserRule{
		target:         target,
		isBareCatchAll: !hasMatch,
	}, true
}

func isWildcardAddr(addr string) bool {
	a := strings.ToLower(strings.TrimSpace(addr))
	return a == "0.0.0.0/0" || a == "::/0" || a == "anywhere" || a == "0.0.0.0/0.0.0.0"
}

func stripCComments(s string) string {
	for {
		start := strings.Index(s, "/*")
		if start == -1 {
			break
		}
		end := strings.Index(s[start+2:], "*/")
		if end == -1 {
			s = s[:start]
			break
		}
		s = s[:start] + " " + s[start+2+end+2:]
	}
	return strings.TrimSpace(s)
}

func splitRuleTokens(line string) []string {
	var tokens []string
	var cur strings.Builder
	inToken := false
	var quote byte
	escaped := false

	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			cur.WriteByte(c)
			inToken = true
			escaped = false
			continue
		}
		if c == '\\' && quote != '\'' {
			escaped = true
			inToken = true
			continue
		}
		if quote != 0 {
			if c == quote {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
			inToken = true
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			inToken = true
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			if inToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				inToken = false
			}
			continue
		}
		cur.WriteByte(c)
		inToken = true
	}
	if inToken {
		tokens = append(tokens, cur.String())
	}
	return tokens
}
