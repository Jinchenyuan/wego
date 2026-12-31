package middleware

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
)

var ErrUnauthenticated = errors.New("unauthenticated")

type principalContextKey struct{}

type Principal struct {
	Subject    string
	Attributes map[string]string
}

type Authenticator interface {
	Authenticate(context.Context, string) (Principal, error)
}

type AuthenticatorFunc func(context.Context, string) (Principal, error)

func (f AuthenticatorFunc) Authenticate(ctx context.Context, credential string) (Principal, error) {
	if f == nil {
		return Principal{}, ErrUnauthenticated
	}
	return f(ctx, credential)
}

func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	principal, ok := ctx.Value(principalContextKey{}).(Principal)
	return principal, ok
}

func Authenticate(authenticator Authenticator, excludePaths ...string) gin.HandlerFunc {
	excludePaths = slices.Clone(excludePaths)
	return func(c *gin.Context) {
		if path := c.FullPath(); path != "" && slices.Contains(excludePaths, path) {
			c.Next()
			return
		}
		if authenticator == nil {
			abortUnauthorized(c, "authentication is not configured")
			return
		}
		credential, ok := bearerCredential(c.Request.Header.Values("Authorization"))
		if !ok {
			abortUnauthorized(c, "invalid authorization header")
			return
		}
		principal, err := authenticator.Authenticate(c.Request.Context(), credential)
		if err != nil || strings.TrimSpace(principal.Subject) == "" {
			abortUnauthorized(c, "invalid credentials")
			return
		}
		ctx := context.WithValue(c.Request.Context(), principalContextKey{}, principal)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

func AuthMiddleware(idKey string, getCacheToken func(id string) string, excludePaths ...string) gin.HandlerFunc {
	excludePaths = slices.Clone(excludePaths)
	return func(c *gin.Context) {
		if path := c.FullPath(); path != "" && slices.Contains(excludePaths, path) {
			c.Next()
			return
		}
		token, ok := bearerCredential(c.Request.Header.Values("Authorization"))
		if !ok || getCacheToken == nil {
			abortUnauthorized(c, "invalid authorization header")
			return
		}
		id := strings.TrimSpace(c.GetHeader(idKey))
		if id == "" || getCacheToken(id) != token {
			abortUnauthorized(c, "invalid token")
			return
		}
		c.Next()
	}
}

func bearerCredential(headers []string) (string, bool) {
	if len(headers) != 1 {
		return "", false
	}
	scheme, value, ok := strings.Cut(headers[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	credential := strings.Trim(value, " ")
	return credential, credential != "" && !strings.ContainsAny(credential, " ,\t\r\n")
}

func abortUnauthorized(c *gin.Context, message string) {
	c.Header("WWW-Authenticate", "Bearer")
	c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": message})
}
