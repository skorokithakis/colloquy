package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strings"

	"colloquy/internal/config"
)

const sessionCookieName = "colloquy_session"

// authorization decides whether a request may use a session or the page.
type authorization struct {
	origin string
	token  string
	// cookie is derived from token, so rotating the token invalidates it.
	cookie string
	secure bool
}

func newAuthorization(origin string, token config.Secret, secure bool) authorization {
	a := authorization{origin: origin, token: token.Reveal(), secure: secure}
	if a.token != "" {
		a.cookie = deriveCookie(a.token)
	}
	return a
}

func deriveCookie(token string) string {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte("colloquy session cookie v1"))
	return hex.EncodeToString(mac.Sum(nil))
}

// constantTimeEqual compares two values without leaking their lengths or
// contents. Hashing first keeps the compared slices the same length.
func constantTimeEqual(first, second string) bool {
	firstHash := sha256.Sum256([]byte(first))
	secondHash := sha256.Sum256([]byte(second))
	return subtle.ConstantTimeCompare(firstHash[:], secondHash[:]) == 1
}

func parseBearer(value string) (string, bool) {
	fields := strings.Fields(value)
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
		return "", false
	}
	return fields[1], true
}

func (a authorization) originExact(request *http.Request) (present, exact bool) {
	values := request.Header.Values("Origin")
	if len(values) == 0 {
		return false, false
	}
	return true, len(values) == 1 && values[0] == a.origin
}

// sessionStatus returns zero when the request may upgrade to a session, or the
// HTTP status to reject it with before the upgrade.
func (a authorization) sessionStatus(request *http.Request) int {
	present, exact := a.originExact(request)
	if present && !exact {
		return http.StatusForbidden
	}
	headers := request.Header.Values("Authorization")
	if len(headers) > 0 {
		if len(headers) != 1 {
			return http.StatusUnauthorized
		}
		token, ok := parseBearer(headers[0])
		if !ok || a.token == "" || !constantTimeEqual(token, a.token) {
			return http.StatusUnauthorized
		}
		return 0
	}
	if a.token != "" {
		cookie, err := request.Cookie(sessionCookieName)
		if err != nil || !constantTimeEqual(cookie.Value, a.cookie) {
			return http.StatusUnauthorized
		}
		if !present {
			return http.StatusForbidden
		}
		return 0
	}
	if !present || !exact {
		return http.StatusForbidden
	}
	return 0
}

// pageAllowed reports whether the browser has already authenticated. The page
// itself needs no Origin, because loading it changes nothing; the session and
// login endpoints check Origin.
func (a authorization) pageAllowed(request *http.Request) bool {
	if a.token == "" {
		return true
	}
	headers := request.Header.Values("Authorization")
	if len(headers) > 0 {
		if len(headers) != 1 {
			return false
		}
		token, ok := parseBearer(headers[0])
		return ok && constantTimeEqual(token, a.token)
	}
	cookie, err := request.Cookie(sessionCookieName)
	return err == nil && constantTimeEqual(cookie.Value, a.cookie)
}

func (a authorization) setSessionCookie(writer http.ResponseWriter) {
	http.SetCookie(writer, &http.Cookie{
		Name:     sessionCookieName,
		Value:    a.cookie,
		Path:     "/",
		HttpOnly: true,
		Secure:   a.secure,
		SameSite: http.SameSiteStrictMode,
	})
}
