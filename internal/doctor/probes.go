package doctor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	defaultPublicIPTimeout  = 5 * time.Second
	defaultPortProbeTimeout = 3 * time.Second
	defaultUDPReadTimeout   = 500 * time.Millisecond
)

var defaultPublicIPEndpoints = []string{
	"https://api.ipify.org",
	"https://ifconfig.me/ip",
}

// DefaultPublicIPFunc returns a PublicIPFunc compatible with Runner.PublicIPFunc
// that queries https://api.ipify.org with fallback to https://ifconfig.me/ip.
// If client is nil, a default http.Client with a 5s timeout is used.
func DefaultPublicIPFunc(client *http.Client) func(ctx context.Context) (string, error) {
	return publicIPFuncWithEndpoints(client, defaultPublicIPEndpoints)
}

func publicIPFuncWithEndpoints(client *http.Client, endpoints []string) func(ctx context.Context) (string, error) {
	if client == nil {
		client = &http.Client{Timeout: defaultPublicIPTimeout}
	}
	return func(ctx context.Context) (string, error) {
		var errs []string
		for _, endpoint := range endpoints {
			ip, err := fetchPublicIP(ctx, client, endpoint)
			if err == nil {
				return ip, nil
			}
			errs = append(errs, fmt.Sprintf("%s: %v", endpoint, err))
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
		}
		if len(errs) == 0 {
			return "", errors.New("no public IP lookup endpoints configured")
		}
		return "", fmt.Errorf("public IP lookup failed (%s)", strings.Join(errs, "; "))
	}
}

func fetchPublicIP(ctx context.Context, client *http.Client, endpoint string) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, defaultPublicIPTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	if err != nil {
		return "", err
	}

	trimmed := strings.TrimSpace(string(body))
	ip := net.ParseIP(trimmed)
	if ip == nil {
		return "", fmt.Errorf("invalid IP response %q", trimmed)
	}
	return ip.String(), nil
}

// DefaultPortProbeFunc returns a PortProbeFunc compatible with Runner.PortProbeFunc.
// For TCP, it performs a dial with a 3s timeout. If host is empty, it tries publicIPFunc
// and falls back to 127.0.0.1.
// For UDP, it performs a best-effort connected dial plus short write/read probe to detect
// immediate ICMP port-unreachable (connection refused) responses.
func DefaultPortProbeFunc(publicIPFunc func(ctx context.Context) (string, error)) func(ctx context.Context, host string, port int, proto string) (bool, error) {
	return func(ctx context.Context, host string, port int, proto string) (bool, error) {
		if port <= 0 || port > 65535 {
			return false, fmt.Errorf("invalid port %d", port)
		}

		targetHost := strings.TrimSpace(host)
		if targetHost == "" {
			if publicIPFunc != nil {
				if ip, err := publicIPFunc(ctx); err == nil {
					if parsed := net.ParseIP(strings.TrimSpace(ip)); parsed != nil {
						targetHost = parsed.String()
					}
				}
			}
			if targetHost == "" {
				targetHost = "127.0.0.1"
			}
		}

		protocol := strings.ToLower(strings.TrimSpace(proto))
		if protocol == "" {
			protocol = "tcp"
		}

		addr := net.JoinHostPort(targetHost, strconv.Itoa(port))
		dialer := net.Dialer{Timeout: defaultPortProbeTimeout}

		switch protocol {
		case "tcp":
			conn, err := dialer.DialContext(ctx, "tcp", addr)
			if err != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				return false, nil
			}
			_ = conn.Close()
			return true, nil

		case "udp":
			conn, err := dialer.DialContext(ctx, "udp", addr)
			if err != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				return false, nil
			}
			defer conn.Close()

			deadline := time.Now().Add(defaultUDPReadTimeout)
			if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
				deadline = ctxDeadline
			}
			_ = conn.SetDeadline(deadline)

			if _, err := conn.Write([]byte{0}); err != nil {
				if isConnectionRefused(err) || isUnreachableErr(err) {
					return false, nil
				}
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				return false, nil
			}

			buf := make([]byte, 64)
			if _, err := conn.Read(buf); err != nil {
				if isConnectionRefused(err) || isUnreachableErr(err) {
					return false, nil
				}
				var netErr net.Error
				if errors.As(err, &netErr) && netErr.Timeout() {
					// No immediate ICMP port-unreachable: treat as open/filtered (best-effort UDP).
					return true, nil
				}
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				return false, nil
			}
			return true, nil

		default:
			return false, fmt.Errorf("unsupported protocol %q", proto)
		}
	}
}

func isConnectionRefused(err error) bool {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "connection refused")
}

func isUnreachableErr(err error) bool {
	if errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "no route to host") || strings.Contains(lower, "network is unreachable")
}
