package ai

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
)

func (c *Client) anthropic(ctx context.Context, model, instructions string, messages []Message, onText func(string)) (string, error) {
	payload := map[string]any{"model": model, "messages": c.chatTurns(messages), "max_tokens": 4096}
	if instructions != "" {
		payload["system"] = instructions
	}
	resp, err := c.postStream(ctx, "messages", payload)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if stream := resp.stream(onText); stream != nil {
		return stream.anthropic()
	}
	var result struct {
		Type       string
		StopReason string `json:"stop_reason"`
		Content    []struct{ Type, Text string }
	}
	if err := resp.decode(maxModelResponseBytes, &result); err != nil {
		return "", err
	}
	if result.Type != "message" {
		return "", errors.New("模型响应格式无效")
	}
	if result.StopReason != "end_turn" && result.StopReason != "stop_sequence" {
		return "", errors.New("模型回复未完成，请重新发送")
	}
	var text strings.Builder
	for _, part := range result.Content {
		if part.Type == "text" {
			text.WriteString(part.Text)
		}
	}
	return text.String(), nil
}

// 只接收公开的 text_delta，收到 message_stop 且正常结束时才交付完整回复。
func (s responseStream) anthropic() (string, error) {
	var text strings.Builder
	var reason string
	type messageEvent struct {
		Type    string
		Content struct{ Type, Text string } `json:"content_block"`
		Delta   struct {
			Type, Text string
			Reason     string `json:"stop_reason"`
		}
	}
	var item messageEvent
	for data, err := range s.events() {
		if err != nil {
			return "", err
		}
		item = messageEvent{}
		if json.Unmarshal(data, &item) != nil {
			return "", errors.New("模型返回了无效的流式响应")
		}
		var delta string
		switch item.Type {
		case "content_block_start":
			if item.Content.Type == "text" {
				delta = item.Content.Text
			}
		case "content_block_delta":
			if item.Delta.Type == "text_delta" {
				delta = item.Delta.Text
			}
		case "message_delta":
			reason = item.Delta.Reason
		case "message_stop":
			if reason != "end_turn" && reason != "stop_sequence" {
				return "", errors.New("模型回复未完成，请重新发送")
			}
			return text.String(), nil
		case "error":
			return "", errors.New("模型返回了错误响应")
		}
		if err := s.appendText(&text, delta); err != nil {
			return "", err
		}
	}
	return "", errors.New("模型回复中途断开，请重新发送")
}
