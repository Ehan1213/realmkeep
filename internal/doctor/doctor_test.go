package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/Ehan1213/realmkeep/internal/core"
)

type memStore struct {
	hosts map[string]*core.Host
	ports map[string][]core.PortAllocation
}

func newMemStore() *memStore {
	return &memStore{
		hosts: make(map[string]*core.Host),
		ports: make(map[string][]core.PortAllocation),
	}
}

func (m *memStore) UpsertHost(_ context.Context, host *core.Host) error {
	cp := *host
	m.hosts[host.ID] = &cp
	return nil
}

func (m *memStore) GetHost(_ context.Context, id string) (*core.Host, error) {
	h, ok := m.hosts[id]
	if !ok {
		return nil, core.ErrNotFound
	}
	cp := *h
	return &cp, nil
}

func (m *memStore) ListHosts(_ context.Context) ([]core.Host, error) { return nil, nil }
func (m *memStore) CreateInstance(_ context.Context, _ *core.Instance) error {
	return nil
}
func (m *memStore) GetInstance(_ context.Context, _ string) (*core.Instance, error) {
	return nil, core.ErrNotFound
}
func (m *memStore) GetInstanceBySlug(_ context.Context, _, _ string) (*core.Instance, error) {
	return nil, core.ErrNotFound
}
func (m *memStore) ListInstances(_ context.Context, _ string) ([]core.Instance, error) {
	return nil, nil
}
func (m *memStore) UpdateInstance(_ context.Context, _ *core.Instance) error { return nil }
func (m *memStore) DeleteInstance(_ context.Context, _ string) error         { return nil }
func (m *memStore) AllocatePort(_ context.Context, alloc *core.PortAllocation) error {
	m.ports[alloc.HostID] = append(m.ports[alloc.HostID], *alloc)
	return nil
}
func (m *memStore) ListPorts(_ context.Context, hostID string) ([]core.PortAllocation, error) {
	return append([]core.PortAllocation(nil), m.ports[hostID]...), nil
}
func (m *memStore) ListInstancePorts(_ context.Context, _ string) ([]core.PortAllocation, error) {
	return nil, nil
}
func (m *memStore) ReleaseInstancePorts(_ context.Context, _ string) error { return nil }
func (m *memStore) CreateBackup(_ context.Context, _ *core.Backup) error   { return nil }
func (m *memStore) GetBackup(_ context.Context, _ string) (*core.Backup, error) {
	return nil, core.ErrNotFound
}
func (m *memStore) ListBackups(_ context.Context, _ string) ([]core.Backup, error) {
	return nil, nil
}
func (m *memStore) DeleteBackup(_ context.Context, _ string) error     { return nil }
func (m *memStore) SetSetting(_ context.Context, _ core.Setting) error { return nil }
func (m *memStore) GetSetting(_ context.Context, _ string) (*core.Setting, error) {
	return nil, core.ErrNotFound
}
func (m *memStore) ListSettings(_ context.Context) ([]core.Setting, error) { return nil, nil }
func (m *memStore) AppendAudit(_ context.Context, _ *core.AuditEntry) error {
	return nil
}
func (m *memStore) ListAudit(_ context.Context, _ int) ([]core.AuditEntry, error) { return nil, nil }

func findCheck(t *testing.T, report *Report, id string) CheckResult {
	t.Helper()
	for _, c := range report.Checks {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("check %q not found in report: %+v", id, report.Checks)
	return CheckResult{}
}

func TestUFWFirewall_AllowDenyAndListRules(t *testing.T) {
	var recorded [][]string
	fw := &UFWFirewall{
		CmdFunc: func(_ context.Context, name string, args ...string) ([]byte, []byte, int, error) {
			recorded = append(recorded, append([]string{name}, args...))
			if len(args) >= 2 && args[0] == "status" && args[1] == "numbered" {
				out := `Status: active

     To                         Action      From
     --                         ------      ----
[ 1] 22/tcp                     ALLOW IN    Anywhere                   # SSH
[ 2] 25565/tcp                  ALLOW IN    Anywhere                   # realmkeep mc
[ 3] 8211/udp                   ALLOW IN    192.168.1.0/24
[ 4] 25575/tcp                  DENY IN     Anywhere
`
				return []byte(out), nil, 0, nil
			}
			return []byte("Rule added"), nil, 0, nil
		},
	}

	ctx := context.Background()
	if err := fw.AllowPort(ctx, core.PortRule{Port: 25565, Protocol: "TCP", Comment: "realmkeep mc"}); err != nil {
		t.Fatalf("AllowPort failed: %v", err)
	}
	if err := fw.AllowPort(ctx, core.PortRule{Port: 8211, Protocol: "udp", From: "192.168.1.0/24"}); err != nil {
		t.Fatalf("AllowPort with From failed: %v", err)
	}
	if err := fw.DenyPort(ctx, core.PortRule{Port: 25575, Protocol: "tcp"}); err != nil {
		t.Fatalf("DenyPort failed: %v", err)
	}

	wantCmds := [][]string{
		{"ufw", "allow", "25565/tcp", "comment", "realmkeep mc"},
		{"ufw", "allow", "from", "192.168.1.0/24", "to", "any", "port", "8211", "proto", "udp"},
		{"ufw", "deny", "25575/tcp"},
	}
	if !reflect.DeepEqual(recorded, wantCmds) {
		t.Fatalf("commands mismatch:\n got: %v\nwant: %v", recorded, wantCmds)
	}

	rules, err := fw.ListRules(ctx)
	if err != nil {
		t.Fatalf("ListRules failed: %v", err)
	}
	wantRules := []core.PortRule{
		{Port: 22, Protocol: "tcp", Action: "allow", From: "any", Comment: "SSH"},
		{Port: 25565, Protocol: "tcp", Action: "allow", From: "any", Comment: "realmkeep mc"},
		{Port: 8211, Protocol: "udp", Action: "allow", From: "192.168.1.0/24"},
		{Port: 25575, Protocol: "tcp", Action: "deny", From: "any"},
	}
	if !reflect.DeepEqual(rules, wantRules) {
		t.Fatalf("parsed rules mismatch:\n got: %+v\nwant: %+v", rules, wantRules)
	}

	// Validation errors.
	if err := fw.AllowPort(ctx, core.PortRule{Port: 0, Protocol: "tcp"}); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for port 0, got %v", err)
	}
	if err := fw.DenyPort(ctx, core.PortRule{Port: 80, Protocol: "icmp"}); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for protocol icmp, got %v", err)
	}
}

func TestUFWFirewall_VerifyDockerUserChain(t *testing.T) {
	ctx := context.Background()

	t.Run("healthy", func(t *testing.T) {
		fw := &UFWFirewall{
			CmdFunc: func(_ context.Context, name string, args ...string) ([]byte, []byte, int, error) {
				if name == "ufw" {
					return []byte("Status: active\n"), nil, 0, nil
				}
				return []byte(`Chain DOCKER-USER (1 references)
target     prot opt source               destination
RETURN     all  --  10.0.0.0/8           0.0.0.0/0
DROP       all  --  0.0.0.0/0            0.0.0.0/0
`), nil, 0, nil
			},
		}
		chk, err := fw.VerifyDockerUserChain(ctx)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !chk.UFWActive || !chk.DockerUserExists || len(chk.Issues) != 0 {
			t.Fatalf("expected healthy firewall check, got %+v", chk)
		}
	})

	t.Run("missing_docker_user", func(t *testing.T) {
		fw := &UFWFirewall{
			CmdFunc: func(_ context.Context, name string, _ ...string) ([]byte, []byte, int, error) {
				if name == "ufw" {
					return []byte("Status: active\n"), nil, 0, nil
				}
				return nil, []byte("iptables: No chain/target/match by that name."), 1, errors.New("exit status 1")
			},
		}
		chk, err := fw.VerifyDockerUserChain(ctx)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !chk.UFWActive || chk.DockerUserExists || len(chk.Issues) == 0 {
			t.Fatalf("expected missing DOCKER-USER failure, got %+v", chk)
		}
	})

	t.Run("permissive_default_return_only", func(t *testing.T) {
		fw := &UFWFirewall{
			CmdFunc: func(_ context.Context, name string, _ ...string) ([]byte, []byte, int, error) {
				if name == "ufw" {
					return []byte("Status: active\n"), nil, 0, nil
				}
				return []byte(`Chain DOCKER-USER (1 references)
target     prot opt source               destination
RETURN     all  --  0.0.0.0/0            0.0.0.0/0
`), nil, 0, nil
			},
		}
		chk, err := fw.VerifyDockerUserChain(ctx)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !chk.DockerUserExists || len(chk.Issues) == 0 {
			t.Fatalf("expected issue for bare permissive RETURN, got %+v", chk)
		}
	})

	t.Run("ufw_inactive", func(t *testing.T) {
		fw := &UFWFirewall{
			CmdFunc: func(_ context.Context, name string, _ ...string) ([]byte, []byte, int, error) {
				if name == "ufw" {
					return []byte("Status: inactive\n"), nil, 0, nil
				}
				return []byte(`Chain DOCKER-USER (1 references)
target     prot opt source               destination
ufw-user-forward  all  --  0.0.0.0/0            0.0.0.0/0
`), nil, 0, nil
			},
		}
		chk, err := fw.VerifyDockerUserChain(ctx)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if chk.UFWActive || !chk.DockerUserExists || len(chk.Issues) == 0 {
			t.Fatalf("expected UFW inactive issue, got %+v", chk)
		}
	})

	t.Run("iptables_save_ordered_rules_pass", func(t *testing.T) {
		var iptArgs []string
		fw := &UFWFirewall{
			CmdFunc: func(_ context.Context, name string, args ...string) ([]byte, []byte, int, error) {
				if name == "ufw" {
					return []byte("Status: active\n"), nil, 0, nil
				}
				iptArgs = append([]string(nil), args...)
				return []byte(`-N DOCKER-USER
-A DOCKER-USER -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN
-A DOCKER-USER -i lo -j RETURN
-A DOCKER-USER -i docker0 -j RETURN
-A DOCKER-USER -i br-+ -j RETURN
-A DOCKER-USER -m comment --comment "realmkeep-docker-isolation" -j DROP
`), nil, 0, nil
			},
		}
		chk, err := fw.VerifyDockerUserChain(ctx)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !reflect.DeepEqual(iptArgs, []string{"-S", "DOCKER-USER"}) {
			t.Fatalf("expected iptables -S DOCKER-USER to be preferred, got %v", iptArgs)
		}
		if !chk.UFWActive || !chk.DockerUserExists || len(chk.Issues) != 0 {
			t.Fatalf("expected healthy firewall check, got %+v", chk)
		}
	})

	t.Run("iptables_save_bare_return_before_drop_fails", func(t *testing.T) {
		fw := &UFWFirewall{
			CmdFunc: func(_ context.Context, name string, _ ...string) ([]byte, []byte, int, error) {
				if name == "ufw" {
					return []byte("Status: active\n"), nil, 0, nil
				}
				return []byte(`-N DOCKER-USER
-A DOCKER-USER -j RETURN
-A DOCKER-USER -m comment --comment "realmkeep-docker-isolation" -j DROP
`), nil, 0, nil
			},
		}
		chk, err := fw.VerifyDockerUserChain(ctx)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !chk.DockerUserExists || len(chk.Issues) == 0 {
			t.Fatalf("expected failure when bare RETURN precedes DROP, got %+v", chk)
		}
	})

	t.Run("iptables_save_comment_only_return_before_drop_fails", func(t *testing.T) {
		fw := &UFWFirewall{
			CmdFunc: func(_ context.Context, name string, _ ...string) ([]byte, []byte, int, error) {
				if name == "ufw" {
					return []byte("Status: active\n"), nil, 0, nil
				}
				return []byte(`-N DOCKER-USER
-A DOCKER-USER -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN
-A DOCKER-USER -m comment --comment "docker default" -j RETURN
-A DOCKER-USER -m comment --comment "realmkeep-docker-isolation" -j DROP
`), nil, 0, nil
			},
		}
		chk, err := fw.VerifyDockerUserChain(ctx)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !chk.DockerUserExists || len(chk.Issues) == 0 {
			t.Fatalf("expected failure when comment-only catch-all RETURN precedes DROP, got %+v", chk)
		}
	})

	t.Run("iptables_save_ctstate_return_only_fails", func(t *testing.T) {
		fw := &UFWFirewall{
			CmdFunc: func(_ context.Context, name string, _ ...string) ([]byte, []byte, int, error) {
				if name == "ufw" {
					return []byte("Status: active\n"), nil, 0, nil
				}
				return []byte(`-N DOCKER-USER
-A DOCKER-USER -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN
-A DOCKER-USER -i lo -j RETURN
`), nil, 0, nil
			},
		}
		chk, err := fw.VerifyDockerUserChain(ctx)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !chk.DockerUserExists || len(chk.Issues) == 0 {
			t.Fatalf("expected failure when no DROP/REJECT/UFW enforcement rule exists, got %+v", chk)
		}
	})

	t.Run("iptables_save_ufw_jump_before_bare_return_passes", func(t *testing.T) {
		fw := &UFWFirewall{
			CmdFunc: func(_ context.Context, name string, _ ...string) ([]byte, []byte, int, error) {
				if name == "ufw" {
					return []byte("Status: active\n"), nil, 0, nil
				}
				return []byte(`-N DOCKER-USER
-A DOCKER-USER -j ufw-user-forward
-A DOCKER-USER -j RETURN
`), nil, 0, nil
			},
		}
		chk, err := fw.VerifyDockerUserChain(ctx)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !chk.UFWActive || !chk.DockerUserExists || len(chk.Issues) != 0 {
			t.Fatalf("expected pass when UFW-* rule precedes bare RETURN, got %+v", chk)
		}
	})

	t.Run("iptables_save_reject_passes", func(t *testing.T) {
		fw := &UFWFirewall{
			CmdFunc: func(_ context.Context, name string, _ ...string) ([]byte, []byte, int, error) {
				if name == "ufw" {
					return []byte("Status: active\n"), nil, 0, nil
				}
				return []byte(`-N DOCKER-USER
-A DOCKER-USER -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN
-A DOCKER-USER -i eth0 -j REJECT
`), nil, 0, nil
			},
		}
		chk, err := fw.VerifyDockerUserChain(ctx)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !chk.UFWActive || !chk.DockerUserExists || len(chk.Issues) != 0 {
			t.Fatalf("expected pass with REJECT enforcement rule, got %+v", chk)
		}
	})

	t.Run("iptables_save_empty_chain_fails", func(t *testing.T) {
		fw := &UFWFirewall{
			CmdFunc: func(_ context.Context, name string, _ ...string) ([]byte, []byte, int, error) {
				if name == "ufw" {
					return []byte("Status: active\n"), nil, 0, nil
				}
				return []byte("-N DOCKER-USER\n"), nil, 0, nil
			},
		}
		chk, err := fw.VerifyDockerUserChain(ctx)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !chk.DockerUserExists || len(chk.Issues) == 0 {
			t.Fatalf("expected failure for empty DOCKER-USER chain, got %+v", chk)
		}
	})

	t.Run("iptables_fallback_to_list_verbose_passes", func(t *testing.T) {
		var calls [][]string
		fw := &UFWFirewall{
			CmdFunc: func(_ context.Context, name string, args ...string) ([]byte, []byte, int, error) {
				if name == "ufw" {
					return []byte("Status: active\n"), nil, 0, nil
				}
				calls = append(calls, append([]string(nil), args...))
				if len(args) > 0 && args[0] == "-S" {
					return nil, []byte("unsupported -S"), 2, errors.New("exit status 2")
				}
				return []byte(`Chain DOCKER-USER (1 references)
 pkts bytes target     prot opt in     out     source               destination
    0     0 RETURN     all  --  *      *       0.0.0.0/0            0.0.0.0/0            ctstate RELATED,ESTABLISHED
    0     0 RETURN     all  --  lo     *       0.0.0.0/0            0.0.0.0/0
    0     0 RETURN     all  --  docker0 *      0.0.0.0/0            0.0.0.0/0
    0     0 RETURN     all  --  br-+   *       0.0.0.0/0            0.0.0.0/0
    0     0 DROP       all  --  *      *       0.0.0.0/0            0.0.0.0/0            /* realmkeep-docker-isolation */
`), nil, 0, nil
			},
		}
		chk, err := fw.VerifyDockerUserChain(ctx)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if len(calls) != 2 || !reflect.DeepEqual(calls[1], []string{"-L", "DOCKER-USER", "-n", "-v"}) {
			t.Fatalf("expected fallback to iptables -L DOCKER-USER -n -v, got %v", calls)
		}
		if !chk.UFWActive || !chk.DockerUserExists || len(chk.Issues) != 0 {
			t.Fatalf("expected pass on verbose list fallback, got %+v", chk)
		}
	})

	t.Run("iptables_list_non_verbose_bare_return_before_drop_fails", func(t *testing.T) {
		fw := &UFWFirewall{
			CmdFunc: func(_ context.Context, name string, _ ...string) ([]byte, []byte, int, error) {
				if name == "ufw" {
					return []byte("Status: active\n"), nil, 0, nil
				}
				return []byte(`Chain DOCKER-USER (1 references)
target     prot opt source               destination
RETURN     all  --  0.0.0.0/0            0.0.0.0/0
DROP       all  --  0.0.0.0/0            0.0.0.0/0            /* realmkeep-docker-isolation */
`), nil, 0, nil
			},
		}
		chk, err := fw.VerifyDockerUserChain(ctx)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !chk.DockerUserExists || len(chk.Issues) == 0 {
			t.Fatalf("expected failure when bare RETURN precedes DROP in -L -n output, got %+v", chk)
		}
	})

	t.Run("iptables_list_non_verbose_ctstate_only_fails", func(t *testing.T) {
		fw := &UFWFirewall{
			CmdFunc: func(_ context.Context, name string, _ ...string) ([]byte, []byte, int, error) {
				if name == "ufw" {
					return []byte("Status: active\n"), nil, 0, nil
				}
				return []byte(`Chain DOCKER-USER (1 references)
target     prot opt source               destination
RETURN     all  --  0.0.0.0/0            0.0.0.0/0            ctstate RELATED,ESTABLISHED
`), nil, 0, nil
			},
		}
		chk, err := fw.VerifyDockerUserChain(ctx)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !chk.DockerUserExists || len(chk.Issues) == 0 {
			t.Fatalf("expected failure for ctstate RETURN without enforcement rule in -L -n output, got %+v", chk)
		}
	})

	t.Run("iptables_list_non_verbose_ctstate_and_drop_passes", func(t *testing.T) {
		fw := &UFWFirewall{
			CmdFunc: func(_ context.Context, name string, _ ...string) ([]byte, []byte, int, error) {
				if name == "ufw" {
					return []byte("Status: active\n"), nil, 0, nil
				}
				return []byte(`Chain DOCKER-USER (1 references)
target     prot opt source               destination
RETURN     all  --  0.0.0.0/0            0.0.0.0/0            ctstate RELATED,ESTABLISHED
DROP       all  --  0.0.0.0/0            0.0.0.0/0            /* realmkeep-docker-isolation */
`), nil, 0, nil
			},
		}
		chk, err := fw.VerifyDockerUserChain(ctx)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !chk.UFWActive || !chk.DockerUserExists || len(chk.Issues) != 0 {
			t.Fatalf("expected pass for ctstate RETURN followed by DROP in -L -n output, got %+v", chk)
		}
	})
}

func TestRunner_CGNAT(t *testing.T) {
	ctx := context.Background()

	t.Run("clean_lan_and_public_ip", func(t *testing.T) {
		r := &Runner{
			LocalIPsFunc: func() ([]string, error) { return []string{"192.168.1.50/24"}, nil },
			PublicIPFunc: func(context.Context) (string, error) { return "203.0.113.10", nil },
		}
		rep, err := r.Run(ctx, "host-1")
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		chk := findCheck(t, rep, "cgnat")
		if chk.Status != StatusPass {
			t.Fatalf("expected pass, got %s (%s)", chk.Status, chk.Summary)
		}
	})

	t.Run("rfc6598_on_host_nic", func(t *testing.T) {
		r := &Runner{
			LocalIPsFunc: func() ([]string, error) { return []string{"100.64.42.10/10"}, nil },
			PublicIPFunc: func(context.Context) (string, error) { return "203.0.113.10", nil },
		}
		rep, err := r.Run(ctx, "host-1")
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		chk := findCheck(t, rep, "cgnat")
		if chk.Status != StatusWarn {
			t.Fatalf("expected warn for 100.64.0.0/10 on NIC, got %s (%s)", chk.Status, chk.Summary)
		}
		if !strings.Contains(chk.Summary, "100.64.42.10") {
			t.Fatalf("expected summary to mention CGNAT IP, got %q", chk.Summary)
		}
	})

	t.Run("rfc6598_on_wan_ip", func(t *testing.T) {
		r := &Runner{
			LocalIPsFunc: func() ([]string, error) { return []string{"192.168.1.50/24"}, nil },
			PublicIPFunc: func(context.Context) (string, error) { return "100.127.10.5", nil },
		}
		rep, err := r.Run(ctx, "host-1")
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		chk := findCheck(t, rep, "cgnat")
		if chk.Status != StatusWarn {
			t.Fatalf("expected warn for 100.64.0.0/10 WAN IP, got %s (%s)", chk.Status, chk.Summary)
		}
	})

	t.Run("double_nat_rfc1918_wan", func(t *testing.T) {
		r := &Runner{
			LocalIPsFunc: func() ([]string, error) { return []string{"192.168.50.10/24"}, nil },
			PublicIPFunc: func(context.Context) (string, error) { return "10.0.0.2", nil },
		}
		rep, err := r.Run(ctx, "host-1")
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		chk := findCheck(t, rep, "cgnat")
		if chk.Status != StatusWarn {
			t.Fatalf("expected warn for double-NAT RFC1918 WAN IP, got %s (%s)", chk.Status, chk.Summary)
		}
		if !strings.Contains(strings.ToLower(chk.Summary), "double-nat") {
			t.Fatalf("expected double-nat in summary, got %q", chk.Summary)
		}
	})

	t.Run("public_ip_mismatch", func(t *testing.T) {
		r := &Runner{
			LocalIPsFunc: func() ([]string, error) { return []string{"198.51.100.20/24"}, nil },
			PublicIPFunc: func(context.Context) (string, error) { return "203.0.113.10", nil },
		}
		rep, err := r.Run(ctx, "host-1")
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		chk := findCheck(t, rep, "cgnat")
		if chk.Status != StatusWarn {
			t.Fatalf("expected warn for public IP mismatch, got %s (%s)", chk.Status, chk.Summary)
		}
	})
}

func TestRunner_Ports(t *testing.T) {
	ctx := context.Background()

	t.Run("skip_when_only_loopback_ports", func(t *testing.T) {
		st := newMemStore()
		_ = st.AllocatePort(ctx, &core.PortAllocation{
			HostID: "h1", InstanceID: "i1", Purpose: "rcon", Protocol: "tcp", HostPort: 25575, ContainerPort: 25575, BindAddr: "127.0.0.1",
		})
		r := &Runner{
			Store: st,
			PortProbeFunc: func(context.Context, string, int, string) (bool, error) {
				t.Fatal("probe should not be called for loopback-only ports")
				return false, nil
			},
		}
		rep, err := r.Run(ctx, "h1")
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		chk := findCheck(t, rep, "ports")
		if chk.Status != StatusSkip {
			t.Fatalf("expected skip, got %s (%s)", chk.Status, chk.Summary)
		}
	})

	t.Run("pass_all_public_ports_reachable", func(t *testing.T) {
		st := newMemStore()
		_ = st.AllocatePort(ctx, &core.PortAllocation{
			HostID: "h1", InstanceID: "i1", Purpose: "rcon", Protocol: "tcp", HostPort: 25575, ContainerPort: 25575, BindAddr: "127.0.0.1",
		})
		_ = st.AllocatePort(ctx, &core.PortAllocation{
			HostID: "h1", InstanceID: "i1", Purpose: "game", Protocol: "tcp", HostPort: 25565, ContainerPort: 25565, BindAddr: "0.0.0.0",
		})
		_ = st.AllocatePort(ctx, &core.PortAllocation{
			HostID: "h1", InstanceID: "i2", Purpose: "game", Protocol: "udp", HostPort: 8211, ContainerPort: 8211, BindAddr: "0.0.0.0",
		})

		var probed []int
		r := &Runner{
			Store:        st,
			PublicIPFunc: func(context.Context) (string, error) { return "203.0.113.5", nil },
			LocalIPsFunc: func() ([]string, error) { return []string{"192.168.1.5"}, nil },
			PortProbeFunc: func(_ context.Context, host string, port int, _ string) (bool, error) {
				if host != "203.0.113.5" {
					t.Fatalf("expected probe host 203.0.113.5, got %q", host)
				}
				probed = append(probed, port)
				return true, nil
			},
		}
		rep, err := r.Run(ctx, "h1")
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		chk := findCheck(t, rep, "ports")
		if chk.Status != StatusPass {
			t.Fatalf("expected pass, got %s (%s)", chk.Status, chk.Summary)
		}
		if !reflect.DeepEqual(probed, []int{25565, 8211}) {
			t.Fatalf("expected probed ports [25565 8211], got %v", probed)
		}
	})

	t.Run("fail_unreachable_port", func(t *testing.T) {
		st := newMemStore()
		_ = st.AllocatePort(ctx, &core.PortAllocation{
			HostID: "h1", InstanceID: "i1", Purpose: "game", Protocol: "tcp", HostPort: 25565, ContainerPort: 25565, BindAddr: "0.0.0.0",
		})
		r := &Runner{
			Store:        st,
			PublicIPFunc: func(context.Context) (string, error) { return "203.0.113.5", nil },
			LocalIPsFunc: func() ([]string, error) { return []string{"192.168.1.5"}, nil },
			PortProbeFunc: func(_ context.Context, _ string, port int, _ string) (bool, error) {
				return port != 25565, nil
			},
		}
		rep, err := r.Run(ctx, "h1")
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		chk := findCheck(t, rep, "ports")
		if chk.Status != StatusFail {
			t.Fatalf("expected fail, got %s (%s)", chk.Status, chk.Summary)
		}
		if !strings.Contains(chk.Summary, "25565/tcp") {
			t.Fatalf("expected 25565/tcp in summary, got %q", chk.Summary)
		}
	})
}

func TestRunner_Firewall(t *testing.T) {
	ctx := context.Background()

	t.Run("healthy", func(t *testing.T) {
		r := &Runner{
			Firewall: &UFWFirewall{
				CmdFunc: func(_ context.Context, name string, _ ...string) ([]byte, []byte, int, error) {
					if name == "ufw" {
						return []byte("Status: active\n"), nil, 0, nil
					}
					return []byte("Chain DOCKER-USER (1 references)\ntarget prot opt source destination\nDROP all -- 0.0.0.0/0 0.0.0.0/0\n"), nil, 0, nil
				},
			},
		}
		rep, err := r.Run(ctx, "h1")
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		chk := findCheck(t, rep, "firewall")
		if chk.Status != StatusPass {
			t.Fatalf("expected pass, got %s (%s)", chk.Status, chk.Summary)
		}
	})

	t.Run("missing_chain", func(t *testing.T) {
		r := &Runner{
			Firewall: &UFWFirewall{
				CmdFunc: func(_ context.Context, name string, _ ...string) ([]byte, []byte, int, error) {
					if name == "ufw" {
						return []byte("Status: active\n"), nil, 0, nil
					}
					return nil, []byte("iptables: No chain/target/match by that name."), 1, errors.New("exit 1")
				},
			},
		}
		rep, err := r.Run(ctx, "h1")
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		chk := findCheck(t, rep, "firewall")
		if chk.Status != StatusFail {
			t.Fatalf("expected fail, got %s (%s)", chk.Status, chk.Summary)
		}
	})
}

func TestRunner_Disk(t *testing.T) {
	ctx := context.Background()

	makeStore := func() *memStore {
		st := newMemStore()
		_ = st.UpsertHost(ctx, &core.Host{
			ID:         "h1",
			Name:       "primary",
			DataPath:   "/srv/games",
			BackupPath: "/mnt/backups",
		})
		return st
	}

	t.Run("healthy", func(t *testing.T) {
		r := &Runner{
			Store: makeStore(),
			DiskSpaceFunc: func(path string) (uint64, uint64, error) {
				return 1000, 500, nil // 50% free
			},
		}
		rep, err := r.Run(ctx, "h1")
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		chk := findCheck(t, rep, "disk")
		if chk.Status != StatusPass {
			t.Fatalf("expected pass, got %s (%s)", chk.Status, chk.Summary)
		}
	})

	t.Run("warn_at_85_percent_used", func(t *testing.T) {
		r := &Runner{
			Store: makeStore(),
			DiskSpaceFunc: func(path string) (uint64, uint64, error) {
				if path == "/srv/games" {
					return 1000, 150, nil // 85% used (15% free)
				}
				return 1000, 600, nil
			},
		}
		rep, err := r.Run(ctx, "h1")
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		chk := findCheck(t, rep, "disk")
		if chk.Status != StatusWarn {
			t.Fatalf("expected warn at 85%% used, got %s (%s)", chk.Status, chk.Summary)
		}
	})

	t.Run("fail_at_95_percent_used", func(t *testing.T) {
		r := &Runner{
			Store: makeStore(),
			DiskSpaceFunc: func(path string) (uint64, uint64, error) {
				if path == "/srv/games" {
					return 1000, 120, nil // 88% used => warn
				}
				return 1000, 50, nil // 95% used (5% free) => fail overrides warn
			},
		}
		rep, err := r.Run(ctx, "h1")
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		chk := findCheck(t, rep, "disk")
		if chk.Status != StatusFail {
			t.Fatalf("expected fail at 95%% used, got %s (%s)", chk.Status, chk.Summary)
		}
	})
}

func TestRunner_SMART(t *testing.T) {
	ctx := context.Background()

	t.Run("pass", func(t *testing.T) {
		r := &Runner{
			BlockDevicesFunc: func(context.Context) ([]core.BlockDevice, error) {
				return []core.BlockDevice{
					{Name: "nvme0n1", Path: "/dev/nvme0n1", Transport: "nvme"},
					{Name: "vda", Path: "/dev/vda", Transport: "virtio"}, // virtual ignored
				}, nil
			},
			CmdFunc: func(_ context.Context, name string, args ...string) ([]byte, []byte, int, error) {
				if name != "smartctl" {
					t.Fatalf("unexpected cmd %s", name)
				}
				return []byte(`{"smart_status":{"passed":true}}`), nil, 0, nil
			},
		}
		rep, err := r.Run(ctx, "h1")
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		chk := findCheck(t, rep, "smart")
		if chk.Status != StatusPass {
			t.Fatalf("expected pass, got %s (%s)", chk.Status, chk.Summary)
		}
	})

	t.Run("fail_unhealthy_drive", func(t *testing.T) {
		r := &Runner{
			BlockDevicesFunc: func(context.Context) ([]core.BlockDevice, error) {
				return []core.BlockDevice{
					{Name: "sda", Path: "/dev/sda", Transport: "sata"},
				}, nil
			},
			CmdFunc: func(_ context.Context, _ string, _ ...string) ([]byte, []byte, int, error) {
				// smartctl exits non-zero (bit 3 = 8) when SMART health fails.
				return []byte(`{"smart_status":{"passed":false}}`), nil, 8, errors.New("exit status 8")
			},
		}
		rep, err := r.Run(ctx, "h1")
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		chk := findCheck(t, rep, "smart")
		if chk.Status != StatusFail {
			t.Fatalf("expected fail, got %s (%s)", chk.Status, chk.Summary)
		}
	})

	t.Run("skip_missing_smartctl", func(t *testing.T) {
		r := &Runner{
			BlockDevicesFunc: func(context.Context) ([]core.BlockDevice, error) {
				return []core.BlockDevice{
					{Name: "sda", Path: "/dev/sda", Transport: "sata"},
				}, nil
			},
			CmdFunc: func(_ context.Context, _ string, _ ...string) ([]byte, []byte, int, error) {
				return nil, nil, -1, exec.ErrNotFound
			},
		}
		rep, err := r.Run(ctx, "h1")
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		chk := findCheck(t, rep, "smart")
		if chk.Status != StatusSkip {
			t.Fatalf("expected skip when smartctl missing, got %s (%s)", chk.Status, chk.Summary)
		}
	})

	t.Run("skip_virtual_devices_and_profile_fallback", func(t *testing.T) {
		profJSON, _ := json.Marshal(core.HostProfile{
			BlockDevices: []core.BlockDevice{
				{Name: "vda", Path: "/dev/vda", Transport: "virtio"},
				{Name: "loop0", Path: "/dev/loop0"},
			},
		})
		st := newMemStore()
		_ = st.UpsertHost(ctx, &core.Host{
			ID:          "h1",
			Name:        "vm",
			ProfileJSON: string(profJSON),
		})
		r := &Runner{
			Store: st,
		}
		rep, err := r.Run(ctx, "h1")
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		chk := findCheck(t, rep, "smart")
		if chk.Status != StatusSkip {
			t.Fatalf("expected skip for virtual-only devices, got %s (%s)", chk.Status, chk.Summary)
		}
	})
}

func TestDefaultPublicIPFunc(t *testing.T) {
	ctx := context.Background()

	t.Run("primary_endpoint_returns_valid_ip", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("  203.0.113.42\n"))
		}))
		defer srv.Close()

		fn := publicIPFuncWithEndpoints(srv.Client(), []string{srv.URL})
		got, err := fn(ctx)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "203.0.113.42" {
			t.Fatalf("got %q, want 203.0.113.42", got)
		}
	})

	t.Run("fallback_on_error_and_invalid_body", func(t *testing.T) {
		badStatus := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusBadGateway)
		}))
		defer badStatus.Close()

		badIP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("not-an-ip"))
		}))
		defer badIP.Close()

		good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("198.51.100.7"))
		}))
		defer good.Close()

		fn := publicIPFuncWithEndpoints(good.Client(), []string{badStatus.URL, badIP.URL, good.URL})
		got, err := fn(ctx)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "198.51.100.7" {
			t.Fatalf("got %q, want 198.51.100.7", got)
		}
	})

	t.Run("all_endpoints_fail", func(t *testing.T) {
		bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("garbage"))
		}))
		defer bad.Close()

		fn := publicIPFuncWithEndpoints(bad.Client(), []string{bad.URL})
		if _, err := fn(ctx); err == nil {
			t.Fatal("expected error when all endpoints fail")
		}
	})
}

func TestDefaultPortProbeFunc(t *testing.T) {
	ctx := context.Background()

	t.Run("tcp_open_and_closed", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		openPort := ln.Addr().(*net.TCPAddr).Port

		go func() {
			for {
				conn, acceptErr := ln.Accept()
				if acceptErr != nil {
					return
				}
				_ = conn.Close()
			}
		}()

		probe := DefaultPortProbeFunc(nil)
		ok, err := probe(ctx, "127.0.0.1", openPort, "tcp")
		if err != nil || !ok {
			t.Fatalf("expected open TCP port %d to be reachable, got ok=%v err=%v", openPort, ok, err)
		}

		// Empty host falls back to publicIPFunc.
		probeWithIP := DefaultPortProbeFunc(func(context.Context) (string, error) {
			return "127.0.0.1", nil
		})
		ok, err = probeWithIP(ctx, "", openPort, "tcp")
		if err != nil || !ok {
			t.Fatalf("expected empty host with publicIPFunc fallback to reach %d, got ok=%v err=%v", openPort, ok, err)
		}

		// Close listener and verify closed port reports unreachable.
		_ = ln.Close()
		ok, err = probe(ctx, "127.0.0.1", openPort, "tcp")
		if err != nil || ok {
			t.Fatalf("expected closed TCP port %d to be unreachable, got ok=%v err=%v", openPort, ok, err)
		}
	})

	t.Run("udp_open_and_closed", func(t *testing.T) {
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.ListenPacket: %v", err)
		}
		udpPort := pc.LocalAddr().(*net.UDPAddr).Port

		probe := DefaultPortProbeFunc(nil)
		ok, err := probe(ctx, "127.0.0.1", udpPort, "udp")
		if err != nil || !ok {
			t.Fatalf("expected listening UDP port %d to be open/reachable, got ok=%v err=%v", udpPort, ok, err)
		}

		_ = pc.Close()
		ok, err = probe(ctx, "127.0.0.1", udpPort, "udp")
		if err != nil {
			t.Fatalf("unexpected error probing closed UDP port %d: %v", udpPort, err)
		}
		if ok {
			t.Fatalf("expected closed loopback UDP port %d to report unreachable via ICMP port unreachable", udpPort)
		}
	})

	t.Run("invalid_port_and_protocol", func(t *testing.T) {
		probe := DefaultPortProbeFunc(nil)
		if _, err := probe(ctx, "127.0.0.1", 0, "tcp"); err == nil {
			t.Fatal("expected error for port 0")
		}
		if _, err := probe(ctx, "127.0.0.1", 25565, "icmp"); err == nil {
			t.Fatal("expected error for unsupported protocol icmp")
		}
	})
}
