package auth

import (
	"net/http"
	"net/url"
	"strings"
)

// Browser session cookies are stored under two names. A page on any host below
// the platform domain can plant a cookie with a plain name for every other host,
// but browsers accept a __Host- name only from the host it belongs to.
//
// v0.3.23 reads and writes only the plain names, and its replicas can serve the
// same browser. Both names are therefore written, and the __Host- refresh token
// marks which plain one is genuine.
const (
	AccessTokenCookie      = "access_token"
	RefreshTokenCookie     = "refresh_token"
	HostAccessTokenCookie  = "__Host-access_token"
	HostRefreshTokenCookie = "__Host-refresh_token"
)

// SessionCookies is the browser session a request carries.
type SessionCookies struct {
	Access  string
	Refresh string
	// Conflict reports several different plain refresh tokens with nothing to
	// tell which one is genuine. Access and Refresh are then empty: a planted
	// token would sign the visitor in to another account, and a stale one would
	// revoke the visitor's session.
	Conflict bool
}

// ReadSessionCookies selects the browser session of r from its headers alone.
//
//   - The __Host- refresh token has no plain counterpart or equals one: this
//     release wrote the session last, so only the __Host- pair counts.
//   - Otherwise a v0.3.23 replica wrote the session last, or the browser has no
//     __Host- cookies yet, and the plain names count.
func ReadSessionCookies(r *http.Request) SessionCookies {
	if r == nil || len(r.Header["Cookie"]) == 0 {
		return SessionCookies{}
	}
	var hostAccess, hostRefresh string
	var access, refresh plainCookie
	for _, cookie := range r.Cookies() {
		switch cookie.Name {
		case HostAccessTokenCookie:
			hostAccess = cookieValue(cookie.Value)
		case HostRefreshTokenCookie:
			hostRefresh = cookieValue(cookie.Value)
		case AccessTokenCookie:
			access.add(cookieValue(cookie.Value))
		case RefreshTokenCookie:
			refresh.add(cookieValue(cookie.Value))
		}
	}
	if hostRefresh != "" && (refresh.first == "" || refresh.contains(hostRefresh)) {
		return SessionCookies{Access: hostAccess, Refresh: hostRefresh}
	}
	if len(refresh.others) > 0 {
		return SessionCookies{Conflict: true}
	}
	session := SessionCookies{Refresh: refresh.first}
	if len(access.others) == 0 {
		session.Access = access.first
	}
	return session
}

// plainCookie collects the different non-empty values sent under one name.
type plainCookie struct {
	first  string
	others []string
}

func (p *plainCookie) add(value string) {
	switch {
	case value == "" || p.contains(value):
	case p.first == "":
		p.first = value
	default:
		p.others = append(p.others, value)
	}
}

func (p *plainCookie) contains(value string) bool {
	if p.first == value {
		return true
	}
	for _, other := range p.others {
		if other == value {
			return true
		}
	}
	return false
}

// cookieValue undoes the query escaping that gin applies when it sets a cookie.
func cookieValue(raw string) string {
	if !strings.ContainsAny(raw, "%+") {
		return raw
	}
	value, err := url.QueryUnescape(raw)
	if err != nil {
		return ""
	}
	return value
}
