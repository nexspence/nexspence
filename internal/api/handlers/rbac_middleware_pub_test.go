package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

// `dart pub` drops its stored token on a 401 and keeps it on a 403, and prints
// the Bearer challenge's message in both cases.
func TestChallengePub(t *testing.T) {
	for user, want := range map[string]int{"": http.StatusUnauthorized, "u1": http.StatusForbidden} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		challengePub(c, user)
		assert.Equal(t, want, rec.Code)
		assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `Bearer realm="pub", message=`)
		assert.Contains(t, rec.Body.String(), `"error"`)
	}
}
