package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"unicode"
)

var (
	errResponsesUnsupported    = errors.New("模型服务未提供 Responses 接口")
	errPreviousResponseMissing = errors.New("上次模型响应已失效")
	errContinuationBadRequest  = errors.New("模型服务返回 HTTP 400，续接请求被拒绝")
)

type responseProblem struct {
	Code    string
	Type    string
	Param   string
	Message string
}

func (p responseProblem) previousMissing() bool {
	message := strings.ToLower(p.Message)
	switch p.Code {
	case "previous_response_not_found", "previous_response_id_not_found":
		return true
	}
	named := strings.Contains(message, "previous response") || strings.Contains(message, "previous_response_id")
	return p.Param == "previous_response_id" || named && (strings.Contains(message, "not found") || strings.Contains(message, "expired") ||
		strings.Contains(message, "does not exist") || strings.Contains(message, "no response found") ||
		strings.Contains(message, "could not be found") || strings.Contains(message, "not persisted") ||
		strings.Contains(message, "unsupported") || strings.Contains(message, "not support") || strings.Contains(message, "only supported") ||
		strings.Contains(message, "unknown parameter") || strings.Contains(message, "unrecognized"))
}

// 只识别没有具体原因的 Bad Request。其他参数、鉴权、额度等错误保留原处理。
func (p responseProblem) genericBadRequest() bool {
	if p.Param != "" || (p.Code == "" && p.Type == "" && p.Message == "") {
		return false
	}
	for _, value := range []string{p.Code, p.Type, p.Message} {
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "", "400", "bad_request", "bad_request_error", "bad request", "400 bad request", "invalid_request", "invalid_request_error", "invalid request":
		default:
			return false
		}
	}
	return true
}

// 网关错误可放在顶层或 error 对象中，也可只有一句纯文本。
func (c *Client) responseProblem(body []byte) responseProblem {
	var envelope struct {
		responseProblem
		Error      json.RawMessage
		StatusCode json.Number
		Detail     string
	}
	if json.Unmarshal(body, &envelope) != nil {
		return responseProblem{Message: strings.TrimSpace(string(body))}
	}
	outer := envelope.responseProblem
	if outer.Type == "error" {
		outer.Type = ""
	}
	if outer.Message == "" || outer.genericBadRequest() {
		if envelope.Detail != "" {
			outer.Message = envelope.Detail
		}
	}
	// 明确的鉴权、输入等错误优先于包装字段中的通用 Bad Request。
	if outer != (responseProblem{}) && !outer.genericBadRequest() {
		return outer
	}
	if envelope.StatusCode != "" && envelope.StatusCode != "400" {
		return responseProblem{Code: envelope.StatusCode.String(), Message: outer.Message}
	}
	if len(envelope.Error) > 0 && string(envelope.Error) != "null" {
		var nested responseProblem
		if json.Unmarshal(envelope.Error, &nested) != nil {
			if err := json.Unmarshal(envelope.Error, &nested.Message); err != nil {
				return responseProblem{Message: string(envelope.Error)}
			}
		}
		return nested
	}
	if outer == (responseProblem{}) {
		outer.Code = envelope.StatusCode.String()
	}
	return outer
}

// 只对明确的路由不存在作降级，模型或历史响应不存在均有独立含义。
func (p responseProblem) routeMissing(body []byte) bool {
	message := strings.ToLower(strings.TrimSpace(p.Message))
	if p.Param == "model" || strings.Contains(p.Code, "model") || strings.Contains(message, "model") {
		return false
	}
	switch p.Code {
	case "unknown_endpoint", "endpoint_not_found", "route_not_found":
		return true
	}
	if message == "" {
		message = strings.ToLower(strings.TrimSpace(string(body)))
	}
	return message == "404 page not found" || message == "route not found" ||
		strings.Contains(message, "cannot post /") && strings.Contains(message, "/responses") ||
		strings.Contains(message, "/responses") && (strings.Contains(message, "invalid url") ||
			strings.Contains(message, "unknown endpoint") || strings.Contains(message, "not supported") ||
			strings.Contains(message, "route not found")) ||
		(strings.HasPrefix(message, "<html") || strings.HasPrefix(message, "<!doctype html")) && strings.Contains(message, "404")
}

// Responses 的路由及续接错误可在上层触发协议切换或历史重建。
func (p responseProblem) responsesError(status int, body []byte, hasPrevious bool) error {
	switch status {
	case http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return errResponsesUnsupported
	case http.StatusNotFound, http.StatusBadRequest, http.StatusUnprocessableEntity:
		if hasPrevious && p.previousMissing() {
			return errPreviousResponseMissing
		}
		if status == http.StatusNotFound && p.routeMissing(body) {
			return errResponsesUnsupported
		}
		if hasPrevious && status == http.StatusBadRequest && (len(bytes.TrimSpace(body)) == 0 || p.genericBadRequest()) {
			return errContinuationBadRequest
		}
	}
	return nil
}

type storedResponse struct {
	ID     string
	Store  *bool
	Status string
	Error  *responseProblem
	Output []struct {
		Type    string
		Role    string
		Phase   string
		Content []struct {
			Type    string
			Text    string
			Refusal string
		}
	}
}

func (r *storedResponse) result(delta string) (string, string, error) {
	if r.Status != "completed" || r.Error != nil {
		return "", "", errors.New("模型回复未完成，请重新发送")
	}
	id := r.ID
	if r.Store != nil && !*r.Store {
		id = ""
	} else if id == "" || len(id) > 512 || strings.IndexFunc(id, func(c rune) bool { return unicode.IsSpace(c) || unicode.IsControl(c) }) >= 0 {
		return "", "", errors.New("模型未返回有效的响应 ID")
	}
	if r.Output != nil {
		var content strings.Builder
		for _, item := range r.Output {
			if item.Type != "message" || item.Role != "assistant" || item.Phase == "commentary" {
				continue
			}
			for _, part := range item.Content {
				if part.Type == "output_text" {
					content.WriteString(part.Text)
				} else if part.Type == "refusal" && part.Refusal != "" {
					return "", "", errors.New("模型拒绝了这次请求")
				}
			}
		}
		delta = content.String()
	}
	if strings.TrimSpace(delta) == "" || len(delta) > maxModelResponseBytes {
		return "", "", errors.New("模型回复为空或超出大小限制")
	}
	return delta, id, nil
}

func (c *Client) responses(ctx context.Context, model, instructions, previousID string, input []Message, onReply func(string)) (string, string, error) {
	payload := map[string]any{"model": model, "instructions": instructions, "input": input, "store": true}
	if previousID != "" {
		payload["previous_response_id"] = previousID
	}
	resp, err := c.postStream(ctx, "responses", payload)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if stream := resp.stream(onReply); stream != nil {
		return stream.responses(previousID)
	}
	var result storedResponse
	if err := resp.decode(1<<20, &result); err != nil {
		return "", "", err
	}
	if previousID != "" && result.Error != nil && result.Error.previousMissing() {
		return "", "", errPreviousResponseMissing
	}
	return result.result("")
}

// 收到 completed 才记录续接 ID。网络中止、超限、reasoning 和部分计划均不能进入执行流程。
func (s responseStream) responses(previousID string) (string, string, error) {
	var content strings.Builder
	commentary := make(map[int]bool)
	type responseEvent struct {
		Type        string
		Delta       string
		OutputIndex int `json:"output_index"`
		Item        struct{ Phase string }
		Response    storedResponse
		Error       *responseProblem
		responseProblem
	}
	var e responseEvent
	for data, err := range s.events() {
		if err != nil {
			return "", "", err
		}
		e = responseEvent{}
		if string(data) == "[DONE]" {
			break
		}
		if err := json.Unmarshal(data, &e); err != nil {
			return "", "", errors.New("模型返回了无效的流式响应")
		}
		switch e.Type {
		case "response.output_item.added":
			if e.Item.Phase == "commentary" {
				commentary[e.OutputIndex] = true
			}
		case "response.output_text.delta":
			if commentary[e.OutputIndex] {
				continue
			}
			if err := s.appendText(&content, e.Delta); err != nil {
				return "", "", err
			}
		case "response.completed":
			return e.Response.result(content.String())
		case "error", "response.failed", "response.incomplete":
			problem := e.responseProblem
			if e.Response.Error != nil {
				problem = *e.Response.Error
			} else if e.Error != nil {
				problem = *e.Error
			}
			if previousID != "" && problem.previousMissing() {
				return "", "", errPreviousResponseMissing
			}
			if previousID != "" && content.Len() == 0 && problem.genericBadRequest() {
				return "", "", errContinuationBadRequest
			}
			return "", "", errors.New("模型回复未完成，请重新发送")
		}
	}
	return "", "", errors.New("模型回复中途断开，请重新发送")
}
