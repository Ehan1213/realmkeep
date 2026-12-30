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

	iptOut, iptErrOut, iptExit, iptErr := u.runCmd(ctx, "iptables", "-L", "DOCKER-USER", "-n")
	if iptErr != nil || iptExit != 0 {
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

func inspectDockerUserOutput(output string) (exists bool, hasIsolation bool, reason string) {
	inChain := false
	seenHeader := false
	var ruleLines []string

	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "Chain DOCKER-USER") {
			exists = true
			inChain = true
			seenHeader = false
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
		if !seenHeader && strings.HasPrefix(strings.ToLower(line), "target") {
			seenHeader = true
			continue
		}
		ruleLines = append(ruleLines, line)
	}

	if !exists {
		return false, false, "DOCKER-USER chain not present"
	}
	if len(ruleLines) == 0 {
		return true, false, "DOCKER-USER chain has no rules"
	}

	for _, line := range ruleLines {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		target := strings.ToUpper(fields[0])
		if target == "DROP" || target == "REJECT" || strings.HasPrefix(target, "UFW-") {
			return true, true, ""
		}
		// Any non-default RETURN rule (e.g., restricted source/dest or extra match)
		// counts as explicit filtering rather than Docker's bare wildcard RETURN.
		if target == "RETURN" {
			src := fields[3]
			dst := fields[4]
			isWildcard := (src == "0.0.0.0/0" || src == "::/0") && (dst == "0.0.0.0/0" || dst == "::/0")
			if !isWildcard || len(fields) > 5 {
				return true, true, ""
			}
		}
	}

	return true, false, "DOCKER-USER chain contains only default permissive RETURN without isolation rules"
}
