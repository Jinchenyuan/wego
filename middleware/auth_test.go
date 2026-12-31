package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestAuthenticateStoresPrincipal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(Authenticate(AuthenticatorFunc(func(_ context.Context, credential string) (Principal, error) {
		if credential != "valid-token" {
			return Principal{}, ErrUnauthenticated
		}
		return Principal{Subject: "user-1"}, nil
	})))
	router.GET("/private", func(c *gin.Context) {
		principal, ok := PrincipalFromContext(c.Request.Context())
		if !ok {
			c.Status(http.StatusInternalServerError)
			return
		}
		c.String(http.StatusOK, principal.Subject)
	})

	req := httptest.NewRequest(http.MethodGet, "/private", nil)
	req.Header.Set("Authorization", "Bearer valid-token")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Body.String() != "user-1" {
		t.Fatalf("unexpected response: status=%d body=%q", w.Code, w.Body.String())
	}
}

func TestAuthenticateRejectsInvalidCredential(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(Authenticate(AuthenticatorFunc(func(context.Context, string) (Principal, error) {
		return Principal{}, errors.New("rejected")
	})))
	router.GET("/private", func(c *gin.Context) { c.Status(http.StatusNoContent) })

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/private", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusUnauthorized)
	}
}

func TestLegacyAuthMiddleware(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(AuthMiddleware("X-User-ID", func(id string) string {
		if id == "user-1" {
			return "valid-token"
		}
		return ""
	}))
	router.GET("/private", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	req := httptest.NewRequest(http.MethodGet, "/private", nil)
	req.Header.Set("X-User-ID", "user-1")
	req.Header.Set("Authorization", "Bearer valid-token")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusNoContent)
	}
}

func TestAuthenticationBoundary(t *testing.T) {
	called := 0
	auth := AuthenticatorFunc(func(ctx context.Context, token string) (Principal, error) {
		called++
		switch token {
		case "empty":
			return Principal{Subject: " "}, nil
		case "ok":
			return Principal{Subject: "me", Attributes: map[string]string{"role": "owner"}}, nil
		}
		return Principal{}, errors.New("private")
	})
	r := gin.New()
	r.Use(Authenticate(auth, "/open/:id"))
	r.GET("/open/:id", func(c *gin.Context) { c.Status(204) })
	r.GET("/private", func(c *gin.Context) {
		p, ok := PrincipalFromContext(c.Request.Context())
		if !ok || p.Subject != "me" || p.Attributes["role"] != "owner" {
			t.Error(p)
		}
		c.Status(204)
	})
	if request(r, "GET", "/open/123").Code != 204 {
		t.Fatal("route template")
	}
	for _, header := range []string{"", "Bearer", "Bearer ", "Basic ok", "Bearer a b", "Bearer a,b"} {
		w := request(r, "GET", "/private", "Authorization", header)
		if w.Code != 401 || w.Header().Get("WWW-Authenticate") != "Bearer" {
			t.Fatal(header, w)
		}
	}
	if request(r, "GET", "/private", "Authorization", "Bearer ok", "Authorization", "Bearer ok").Code != 401 || called != 0 {
		t.Fatal("ambiguous credential")
	}
	for _, token := range []string{"empty", "invalid"} {
		w := request(r, "GET", "/private", "Authorization", "Bearer "+token)
		if w.Code != 401 || w.Body.String() != `{"error":"invalid credentials"}` {
			t.Fatal(w)
		}
	}
	if request(r, "GET", "/private", "Authorization", "bearer   ok").Code != 204 || called != 3 {
		t.Fatal(called)
	}
}

func TestMissingAuthenticationAndLegacyID(t *testing.T) {
	r := gin.New()
	unexpected := func(*gin.Context) { t.Error("unexpected handler call") }
	r.GET("/missing", Authenticate(nil), unexpected)
	r.GET("/nil", Authenticate(AuthenticatorFunc(nil)), unexpected)
	r.GET("/cache", AuthMiddleware("X-ID", nil), unexpected)
	lookups := 0
	legacy := AuthMiddleware("X-ID", func(id string) string { lookups++; return "other" }, "/open")
	r.GET("/private", legacy, unexpected)
	r.GET("/open", legacy, func(c *gin.Context) { c.Status(204) })
	for _, path := range []string{"/missing", "/nil", "/cache", "/private"} {
		if request(r, "GET", path, "Authorization", "Bearer ok").Code != 401 {
			t.Fatal(path)
		}
	}
	if lookups != 0 || request(r, "GET", "/open").Code != 204 {
		t.Fatal(lookups)
	}
	if request(r, "GET", "/private", "Authorization", "Bearer ok", "X-ID", "user").Code != 401 || lookups != 1 {
		t.Fatal(lookups)
	}
}
