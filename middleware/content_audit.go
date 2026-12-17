package middleware

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/gin-gonic/gin"
)

// contentAuditMaxBodyBytes bounds how much of each request and response body
// one audit record keeps in memory; longer bodies are cut and marked truncated.
const contentAuditMaxBodyBytes = 32 << 20

// contentAuditCapture keeps a bounded copy of one body. Relay routes are tagged
// only after this middleware starts, so the first write decides whether the
// request is audited at all; requests of other routes are never copied.
type contentAuditCapture struct {
	c         *gin.Context
	mu        sync.Mutex
	decided   bool
	active    bool
	body      bytes.Buffer
	truncated bool
}

func (capture *contentAuditCapture) write(data []byte) {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	if !capture.decided {
		capture.decided = true
		capture.active = capture.c.GetString(RouteTagKey) == "relay"
	}
	if !capture.active || len(data) == 0 {
		return
	}
	remain := contentAuditMaxBodyBytes - capture.body.Len()
	if len(data) > remain {
		data = data[:max(remain, 0)]
		capture.truncated = true
	}
	capture.body.Write(data)
}

// contentAuditBody copies the client's original request body as handlers read
// it, before any request plugin replaces the cached body.
type contentAuditBody struct {
	io.ReadCloser
	capture *contentAuditCapture
}

func (body *contentAuditBody) Read(p []byte) (int, error) {
	n, err := body.ReadCloser.Read(p)
	body.capture.write(p[:n])
	return n, err
}

type contentAuditWriter struct {
	gin.ResponseWriter
	capture *contentAuditCapture
}

func (writer *contentAuditWriter) Write(data []byte) (int, error) {
	writer.capture.write(data)
	return writer.ResponseWriter.Write(data)
}

func (writer *contentAuditWriter) WriteString(data string) (int, error) {
	writer.capture.write([]byte(data))
	return writer.ResponseWriter.WriteString(data)
}

func (writer *contentAuditWriter) Unwrap() http.ResponseWriter {
	return writer.ResponseWriter
}

type contentAuditRecord struct {
	Time                  string `json:"time"`
	RequestId             string `json:"request_id"`
	DurationMs            int64  `json:"duration_ms"`
	Method                string `json:"method"`
	Path                  string `json:"path"`
	Status                int    `json:"status"`
	ClientIp              string `json:"client_ip"`
	UserId                int    `json:"user_id"`
	Username              string `json:"username"`
	TokenId               int    `json:"token_id"`
	TokenName             string `json:"token_name"`
	Group                 string `json:"group"`
	Model                 string `json:"model"`
	ChannelId             int    `json:"channel_id"`
	ChannelName           string `json:"channel_name"`
	RequestContentType    string `json:"request_content_type"`
	RequestBody           string `json:"request_body"`
	RequestBodyEncoding   string `json:"request_body_encoding,omitempty"`
	RequestBodyTruncated  bool   `json:"request_body_truncated,omitempty"`
	ResponseContentType   string `json:"response_content_type"`
	ResponseBody          string `json:"response_body"`
	ResponseBodyEncoding  string `json:"response_body_encoding,omitempty"`
	ResponseBodyTruncated bool   `json:"response_body_truncated,omitempty"`
}

// ContentAudit saves each relay request and the response sent back to the
// client (streams included, as sent) to <log-dir>/content_audit/ when
// log_setting.content_audit_enabled is on. Credentials in headers and the query
// string are not recorded. WebSocket sessions are not captured.
func ContentAudit() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !operation_setting.GetLogSetting().ContentAuditEnabled ||
			strings.EqualFold(c.GetHeader("Upgrade"), "websocket") {
			c.Next()
			return
		}
		start := time.Now()
		requestCapture := &contentAuditCapture{c: c}
		responseCapture := &contentAuditCapture{c: c}
		if c.Request.Body != nil {
			c.Request.Body = &contentAuditBody{ReadCloser: c.Request.Body, capture: requestCapture}
		}
		writer := &contentAuditWriter{ResponseWriter: c.Writer, capture: responseCapture}
		c.Writer = writer
		c.Next()

		if c.GetString(RouteTagKey) != "relay" {
			return
		}
		requestCapture.mu.Lock()
		defer requestCapture.mu.Unlock()
		responseCapture.mu.Lock()
		defer responseCapture.mu.Unlock()
		record := contentAuditRecord{
			Time:                  start.Format(time.RFC3339Nano),
			RequestId:             c.GetString(common.RequestIdKey),
			DurationMs:            time.Since(start).Milliseconds(),
			Method:                c.Request.Method,
			Path:                  c.Request.URL.Path,
			Status:                writer.Status(),
			ClientIp:              c.ClientIP(),
			UserId:                common.GetContextKeyInt(c, constant.ContextKeyUserId),
			Username:              common.GetContextKeyString(c, constant.ContextKeyUserName),
			TokenId:               common.GetContextKeyInt(c, constant.ContextKeyTokenId),
			TokenName:             c.GetString("token_name"),
			Group:                 common.GetContextKeyString(c, constant.ContextKeyUsingGroup),
			Model:                 common.GetContextKeyString(c, constant.ContextKeyOriginalModel),
			ChannelId:             common.GetContextKeyInt(c, constant.ContextKeyChannelId),
			ChannelName:           common.GetContextKeyString(c, constant.ContextKeyChannelName),
			RequestContentType:    c.Request.Header.Get("Content-Type"),
			RequestBodyTruncated:  requestCapture.truncated,
			ResponseContentType:   writer.Header().Get("Content-Type"),
			ResponseBodyTruncated: responseCapture.truncated,
		}
		record.RequestBody, record.RequestBodyEncoding = contentAuditText(requestCapture.body.Bytes())
		record.ResponseBody, record.ResponseBodyEncoding = contentAuditText(responseCapture.body.Bytes())
		line, err := common.Marshal(record)
		if err != nil {
			common.SysError(common.LogText("failed to encode content audit record: %s", err.Error()))
			return
		}
		if err := contentAuditLog.append(start, line); err != nil {
			common.SysError(common.LogText("failed to write content audit record: %s", err.Error()))
		}
	}
}

// contentAuditText keeps UTF-8 bodies as text and base64-encodes binary ones
// (audio, images, multipart files) so no byte is lost in the JSON record.
func contentAuditText(body []byte) (string, string) {
	if utf8.Valid(body) {
		return string(body), ""
	}
	return base64.StdEncoding.EncodeToString(body), "base64"
}

// contentAuditFile appends records to one JSONL file per day. Files are
// readable by the server's user only, since they hold user content.
type contentAuditFile struct {
	mu   sync.Mutex
	day  string
	file *os.File
}

var contentAuditLog contentAuditFile

func (sink *contentAuditFile) append(at time.Time, line []byte) error {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	day := at.Format("20060102")
	if sink.file == nil || sink.day != day {
		if sink.file != nil {
			_ = sink.file.Close()
			sink.file = nil
		}
		logDir := *common.LogDir
		if logDir == "" {
			logDir = "./logs"
		}
		dir := filepath.Join(logDir, "content_audit")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		file, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("content-audit-%s.jsonl", day)), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		sink.file, sink.day = file, day
	}
	_, err := sink.file.Write(append(line, '\n'))
	return err
}
