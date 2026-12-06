package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"log"
	"net/http"
	"time"

	"vatsapartment-go/db"
)

const (
	adminSession    = "session"
	tenantSession   = "tenant_session"
	sessionLifetime = 24 * time.Hour
)

func sessionDigest(token string) [32]byte {
	return sha256.Sum256([]byte(token))
}

func startSession(w http.ResponseWriter, r *http.Request, kind, principal string) error {
	var entropy [32]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return err
	}
	token := base64.RawURLEncoding.EncodeToString(entropy[:])
	digest := sessionDigest(token)
	expires := time.Now().Add(sessionLifetime)
	tx, err := db.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if old, err := r.Cookie(kind); err == nil {
		oldDigest := sessionDigest(old.Value)
		if _, err := tx.ExecContext(r.Context(), "DELETE FROM web_sessions WHERE token_hash=$1 AND kind=$2", oldDigest[:], kind); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(r.Context(), "DELETE FROM web_sessions WHERE expires_at <= NOW()"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(r.Context(), "INSERT INTO web_sessions (token_hash, kind, principal, expires_at) VALUES ($1,$2,$3,$4)", digest[:], kind, principal, expires); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: kind, Value: token, Path: "/", Expires: expires,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	return nil
}

func sessionPrincipal(r *http.Request, kind string) string {
	cookie, err := r.Cookie(kind)
	if err != nil {
		return ""
	}
	token, err := base64.RawURLEncoding.DecodeString(cookie.Value)
	if err != nil || len(token) != 32 {
		return ""
	}
	digest := sessionDigest(cookie.Value)
	var principal string
	err = db.DB.QueryRowContext(r.Context(), `
		SELECT s.principal FROM web_sessions s
		WHERE s.token_hash=$1 AND s.kind=$2 AND s.expires_at>NOW()
		AND (($2='session' AND EXISTS (SELECT 1 FROM users WHERE id=s.principal AND role='admin'))
		  OR ($2='tenant_session' AND EXISTS (SELECT 1 FROM tenants WHERE id=s.principal AND status='active')))`,
		digest[:], kind).Scan(&principal)
	if err != nil {
		return ""
	}
	return principal
}

func endSession(w http.ResponseWriter, r *http.Request, kind string) bool {
	if cookie, err := r.Cookie(kind); err == nil {
		digest := sessionDigest(cookie.Value)
		if _, err := db.DB.ExecContext(r.Context(), "DELETE FROM web_sessions WHERE token_hash=$1 AND kind=$2", digest[:], kind); err != nil {
			log.Printf("Session revocation failed: %v", err)
			http.Error(w, "Could not sign out. Please try again.", http.StatusServiceUnavailable)
			return false
		}
	}
	http.SetCookie(w, &http.Cookie{Name: kind, Path: "/", MaxAge: -1,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	return true
}
