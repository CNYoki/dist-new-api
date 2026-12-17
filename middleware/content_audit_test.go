package middleware

import (
	"bufio"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestContentAuditSavesRelayRequestsOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logDir, enabled := *common.LogDir, operation_setting.GetLogSetting().ContentAuditEnabled
	*common.LogDir = t.TempDir()
	operation_setting.GetLogSetting().ContentAuditEnabled = true
	t.Cleanup(func() {
		*common.LogDir = logDir
		operation_setting.GetLogSetting().ContentAuditEnabled = enabled
		contentAuditLog.mu.Lock()
		if contentAuditLog.file != nil {
			_ = contentAuditLog.file.Close()
			contentAuditLog.file = nil
		}
		contentAuditLog.mu.Unlock()
	})

	engine := gin.New()
	engine.Use(ContentAudit())
	echo := func(c *gin.Context) {
		body, err := io.ReadAll(c.Request.Body)
		require.NoError(t, err)
		c.Set("id", 7)
		c.Header("Content-Type", "text/event-stream")
		c.Status(http.StatusOK)
		_, _ = c.Writer.WriteString("data: " + string(body) + "\n\n")
		_, _ = c.Writer.Write([]byte("data: [DONE]\n\n"))
	}
	engine.POST("/v1/chat/completions", RouteTag("relay"), echo)
	engine.POST("/v1/audio/transcriptions", RouteTag("relay"), echo)
	engine.POST("/api/user/login", RouteTag("api"), echo)

	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions?key=secret", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)),
		httptest.NewRequest(http.MethodPost, "/api/user/login", strings.NewReader(`{"password":"secret"}`)),
		httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", strings.NewReader("\xff\xfe")),
	} {
		req.Header.Set("Authorization", "Bearer sk-secret")
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, req)
		require.Equal(t, http.StatusOK, recorder.Code)
	}

	files, err := filepath.Glob(filepath.Join(*common.LogDir, "content_audit", "content-audit-*.jsonl"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	file, err := os.Open(files[0])
	require.NoError(t, err)
	defer file.Close()
	var records []contentAuditRecord
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var record contentAuditRecord
		require.NoError(t, common.Unmarshal(scanner.Bytes(), &record))
		records = append(records, record)
	}
	require.Len(t, records, 2)

	chat := records[0]
	assert.Equal(t, "/v1/chat/completions", chat.Path)
	assert.Equal(t, 7, chat.UserId)
	assert.Equal(t, http.StatusOK, chat.Status)
	assert.Equal(t, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, chat.RequestBody)
	assert.Equal(t, "data: "+chat.RequestBody+"\n\ndata: [DONE]\n\n", chat.ResponseBody)
	assert.Equal(t, "text/event-stream", chat.ResponseContentType)

	audio := records[1]
	assert.Equal(t, "base64", audio.RequestBodyEncoding)
	assert.Equal(t, base64.StdEncoding.EncodeToString([]byte("\xff\xfe")), audio.RequestBody)
	assert.Equal(t, "base64", audio.ResponseBodyEncoding)

	raw, err := os.ReadFile(files[0])
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "secret")
}
