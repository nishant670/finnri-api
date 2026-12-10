package http

import (
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"path/filepath"
	"runtime"
	"strconv"

	"github.com/gin-gonic/gin"

	"finnri/internal/monitoring"
)

const requestIDHeader = "X-Request-ID"

func requestID() gin.HandlerFunc {
	return func(c *gin.Context) {
		var id [16]byte
		_, _ = rand.Read(id[:])
		c.Header(requestIDHeader, hex.EncodeToString(id[:]))
		c.Next()
	}
}

// fail preserves the response contract. The operation is a code chosen by the
// caller and must never be derived from the payload or an error's text.
func fail(c *gin.Context, status int, payload gin.H, operation string, err error) {
	c.Set("reportedFailure", true)
	_, source, line, _ := runtime.Caller(1)
	reportRequestFailure(c, status, operation, err, filepath.Base(source)+":"+strconv.Itoa(line))
	c.JSON(status, payload)
}

func reportRequestFailure(c *gin.Context, status int, operation string, err error, source string) {
	monitoring.ReportFailure(operation, err,
		slog.String("method", c.Request.Method),
		slog.String("route", c.FullPath()),
		slog.String("request_id", c.Writer.Header().Get(requestIDHeader)),
		slog.Int("status", status),
		slog.Uint64("user_id", uint64(c.GetUint("userID"))),
		slog.String("source", source),
	)
}

func reportUnhandledResponses() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Next()
		if status := c.Writer.Status(); status >= http.StatusInternalServerError && !c.GetBool("reportedFailure") {
			reportRequestFailure(c, status, "server_response", nil, "")
		}
	}
}
