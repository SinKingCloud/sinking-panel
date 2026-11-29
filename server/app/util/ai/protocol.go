package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// modelResponse 保存普通文本协议的 HTTP 响应。调用方负责关闭 Body。
type modelResponse struct{ *http.Response }

func (p responseProblem) streamUnsupported() bool {
	reason := strings.ToLower(p.Message)
	return p.Param == "stream" || strings.Contains(reason, "stream") &&
		(strings.Contains(reason, "unsupported") || strings.Contains(reason, "not support"))
}

// 三种文本接口都先请求流式输出，仅在服务明确拒绝 stream 参数时重试一次。
func (c *Client) postStream(ctx context.Context, path string, payload map[string]any) (*modelResponse, error) {
	payload["stream"] = true
	for {
		resp, err := c.post(ctx, path, payload)
		if err != nil || resp.StatusCode == http.StatusOK {
			return resp, err
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 8192))
		resp.Body.Close()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errors.New("模型错误响应读取失败")
		}
		problem := c.responseProblem(body)
		if _, stream := payload["stream"]; stream && (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity) && problem.streamUnsupported() {
			delete(payload, "stream")
			continue
		}
		if path == "responses" {
			if err := problem.responsesError(resp.StatusCode, body, payload["previous_response_id"] != nil); err != nil {
				return nil, err
			}
		}
		if resp.StatusCode == http.StatusNotFound && c.config.Provider != "anthropic" {
			return nil, fmt.Errorf("模型服务返回 HTTP 404，请检查模型 %q 是否可用，以及 Base URL 是否正确", payload["model"])
		}
		return nil, problem.httpError(resp.StatusCode)
	}
}

func (c *Client) post(ctx context.Context, path string, payload any) (*modelResponse, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint.JoinPath(path).String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.authorize(req)
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("模型请求失败，请检查模型地址和网络连接")
	}
	return &modelResponse{resp}, nil
}

func (r *modelResponse) stream(onText func(string)) *responseStream {
	kind, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	if !strings.EqualFold(strings.TrimSpace(kind), "text/event-stream") {
		return nil
	}
	stream := &responseStream{body: r.Body}
	if onText != nil {
		var prefix textPrefix
		stream.onText = func(raw string) {
			if text := prefix.visible(raw); text != "" {
				onText(text)
			}
		}
	}
	return stream
}

func (r *modelResponse) decode(limit int64, result any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		return errors.New("模型响应读取失败或超出大小限制")
	}
	if json.Unmarshal(body, result) != nil {
		return errors.New("模型响应格式无效")
	}
	return nil
}

// 同一轮的工具输出、附件和追问可能各占一条 user 消息。部分网关要求角色交替。
func (c *Client) chatTurns(messages []Message) []Message {
	var turns []Message
	for i := 0; i < len(messages); i++ {
		msg := messages[i]
		if msg.Role == "user" && i+1 < len(messages) && messages[i+1].Role == "user" {
			if turns == nil {
				turns = make([]Message, i, len(messages))
				copy(turns, messages[:i])
			}
			// 一次分配合并整组附件和上下文，长消息不会因反复追加而复制前文。
			end, size := i+1, len(msg.Content)
			for end < len(messages) && messages[end].Role == "user" {
				size += 2 + len(messages[end].Content)
				end++
			}
			var content strings.Builder
			content.Grow(size)
			content.WriteString(msg.Content)
			for _, next := range messages[i+1 : end] {
				content.WriteString("\n\n")
				content.WriteString(next.Content)
			}
			msg.Content = content.String()
			i = end - 1
		}
		if turns != nil {
			turns = append(turns, msg)
		}
	}
	if turns == nil {
		return messages
	}
	return turns
}

// 根据结构化字段提示原因，避免把网关回显的密钥、附件或完整提示词带入会话。
func (p responseProblem) httpError(status int) error {
	reason := ""
	for _, code := range []string{p.Code, p.Type} {
		switch code {
		case "context_length_exceeded", "prompt_too_long":
			reason = "对话内容超出模型的上下文长度"
		case "model_not_found":
			reason = "指定的模型不可用"
		case "invalid_api_key", "authentication_error":
			reason = "模型服务鉴权失败"
		case "insufficient_quota":
			reason = "模型服务额度不足"
		case "rate_limit_exceeded", "rate_limit_error":
			reason = "请求频率超过模型服务限制"
		}
		if reason != "" {
			break
		}
	}
	if reason == "" {
		param := p.Param
		if i := strings.IndexAny(param, ".["); i >= 0 {
			param = param[:i]
		}
		switch param {
		case "model", "messages", "input", "instructions", "previous_response_id", "stream", "store", "max_tokens":
			reason = "模型服务拒绝了参数 " + param
		}
	}
	if reason == "" {
		switch status {
		case http.StatusUnauthorized, http.StatusForbidden:
			reason = "请检查密钥和模型访问权限"
		case http.StatusTooManyRequests:
			reason = "请检查请求频率和模型额度"
		default:
			reason = http.StatusText(status)
		}
	}
	if reason == "" {
		return fmt.Errorf("模型服务返回 HTTP %d", status)
	}
	return fmt.Errorf("模型服务返回 HTTP %d（%s）", status, reason)
}
