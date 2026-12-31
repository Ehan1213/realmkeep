package web

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
	"golang.org/x/crypto/bcrypt"
)

const (
	sessionCookieName      = "realmkeep_session"
	settingAdminPassHash   = "auth.admin_password_hash"
	settingSessionSecret   = "auth.session_secret"
	settingTokenVersion    = "auth.token_version"
	settingSetupCompleted  = "setup.completed"
	sessionLifetimeSeconds = 7 * 24 * 3600
)

func (s *Server) withAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/healthz" || strings.HasPrefix(p, "/static/") {
			next.ServeHTTP(w, r)
			return
		}

		if s.svc == nil {
			if p == "/" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
				s.handleIndexNoService(w, r)
				return
			}
			http.NotFound(w, r)
			return
		}

		ctx := r.Context()
		hasPassword := s.hasAdminPassword(ctx)

		if !hasPassword {
			if p == "/setup" || strings.HasPrefix(p, "/setup/") {
				next.ServeHTTP(w, r)
				return
			}
			if strings.HasPrefix(p, "/api/") || wantsJSON(r) {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "initial setup required"})
				return
			}
			http.Redirect(w, r, "/setup", http.StatusSeeOther)
			return
		}

		if p == "/login" || p == "/logout" {
			if p == "/login" && r.Method == http.MethodGet && s.isAuthenticated(r) {
				http.Redirect(w, r, "/", http.StatusSeeOther)
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		if !s.isAuthenticated(r) {
			if strings.HasPrefix(p, "/api/") || wantsJSON(r) {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
				return
			}
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func (s *Server) hasAdminPassword(ctx context.Context) bool {
	if s.svc == nil {
		return false
	}
	st, err := s.svc.GetSetting(ctx, settingAdminPassHash)
	return err == nil && st != nil && strings.TrimSpace(st.Value) != ""
}

func (s *Server) setAdminPassword(ctx context.Context, password string) error {
	if strings.TrimSpace(password) == "" {
		return fmt.Errorf("%w: password is required", core.ErrInvalidInput)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}
	if err := s.svc.SetSetting(ctx, webActor(), core.Setting{
		Key:   settingAdminPassHash,
		Value: string(hash),
	}); err != nil {
		return err
	}
	if s.getSettingValue(ctx, settingTokenVersion) == "" {
		_ = s.svc.SetSetting(ctx, webActor(), core.Setting{
			Key:   settingTokenVersion,
			Value: "1",
		})
	}
	return nil
}

func (s *Server) verifyAdminPassword(ctx context.Context, password string) bool {
	st, err := s.svc.GetSetting(ctx, settingAdminPassHash)
	if err != nil || st == nil || strings.TrimSpace(st.Value) == "" {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(st.Value), []byte(password)) == nil
}

func (s *Server) ensureSessionSecret(ctx context.Context) ([]byte, error) {
	s.mu.RLock()
	if len(s.sessionSecret) > 0 {
		sec := append([]byte(nil), s.sessionSecret...)
		s.mu.RUnlock()
		return sec, nil
	}
	s.mu.RUnlock()

	if s.svc != nil {
		st, err := s.svc.GetSetting(ctx, settingSessionSecret)
		if err == nil && st != nil && strings.TrimSpace(st.Value) != "" {
			raw, decErr := hex.DecodeString(strings.TrimSpace(st.Value))
			if decErr == nil && len(raw) >= 16 {
				s.mu.Lock()
				s.sessionSecret = raw
				s.mu.Unlock()
				return raw, nil
			}
		} else if err != nil && !errors.Is(err, core.ErrNotFound) {
			return nil, err
		}
	}

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	if s.svc != nil {
		if err := s.svc.SetSetting(ctx, webActor(), core.Setting{
			Key:       settingSessionSecret,
			Value:     hex.EncodeToString(raw),
			Encrypted: true,
		}); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	s.sessionSecret = raw
	s.mu.Unlock()
	return raw, nil
}

func (s *Server) tokenVersion(ctx context.Context) string {
	v := strings.TrimSpace(s.getSettingValue(ctx, settingTokenVersion))
	if v == "" {
		return "1"
	}
	return v
}

func (s *Server) issueSessionCookie(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	secret, err := s.ensureSessionSecret(ctx)
	if err != nil {
		return err
	}
	ver := s.tokenVersion(ctx)
	exp := time.Now().UTC().Add(sessionLifetimeSeconds * time.Second).Unix()
	payload := fmt.Sprintf("v1:%s:%d", ver, exp)
	sig := signHMAC(secret, payload)
	val := payload + ":" + sig

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    val,
		Path:     "/",
		MaxAge:   sessionLifetimeSeconds,
		HttpOnly: true,
		Secure:   isHTTPSRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
	return nil
}

func (s *Server) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Expires:  time.Unix(0, 0),
		HttpOnly: true,
		Secure:   isHTTPSRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) isAuthenticated(r *http.Request) bool {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return false
	}
	parts := strings.Split(c.Value, ":")
	if len(parts) != 4 || parts[0] != "v1" {
		return false
	}
	ver, expStr, sigHex := parts[1], parts[2], parts[3]
	if ver != s.tokenVersion(r.Context()) {
		return false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || time.Now().UTC().Unix() > exp {
		return false
	}
	secret, err := s.ensureSessionSecret(r.Context())
	if err != nil {
		return false
	}
	payload := fmt.Sprintf("v1:%s:%s", ver, expStr)
	expectedSig := signHMAC(secret, payload)
	return subtle.ConstantTimeCompare([]byte(sigHex), []byte(expectedSig)) == 1
}

func signHMAC(secret []byte, payload string) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil))
}

func isHTTPSRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	if !isLoopbackRemoteAddr(r.RemoteAddr) {
		return false
	}
	xfp := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))
	if xfp == "" {
		return false
	}
	first := strings.TrimSpace(strings.Split(xfp, ",")[0])
	return strings.EqualFold(first, "https")
}

func isLoopbackRemoteAddr(remoteAddr string) bool {
	host := strings.TrimSpace(remoteAddr)
	if host == "" {
		return false
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type loginPageData struct {
	basePageData
}

func (s *Server) handleLoginGet(w http.ResponseWriter, r *http.Request) {
	data := loginPageData{
		basePageData: s.baseData(r, "login", false),
	}
	s.render(w, http.StatusOK, "login.html", data)
}

func (s *Server) handleLoginPost(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		data := loginPageData{basePageData: s.baseData(r, "login", false)}
		data.FlashError = "Invalid form submission"
		s.render(w, http.StatusBadRequest, "login.html", data)
		return
	}

	password := r.FormValue("password")
	if !s.verifyAdminPassword(r.Context(), password) {
		data := loginPageData{basePageData: s.baseData(r, "login", false)}
		data.FlashError = "Invalid password"
		s.render(w, http.StatusUnauthorized, "login.html", data)
		return
	}

	if err := s.issueSessionCookie(w, r); err != nil {
		data := loginPageData{basePageData: s.baseData(r, "login", false)}
		data.FlashError = fmt.Sprintf("Failed to create session: %v", err)
		s.render(w, http.StatusInternalServerError, "login.html", data)
		return
	}

	if s.getSettingValue(r.Context(), settingSetupCompleted) != "true" {
		http.Redirect(w, r, "/setup?step=2", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleLogoutPost(w http.ResponseWriter, r *http.Request) {
	s.clearSessionCookie(w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}
