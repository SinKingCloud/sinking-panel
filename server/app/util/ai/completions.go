package ai

import (
	"context"
	"errors"
)

func (c *Client) completions(ctx context.Context, model string, messages []Message, onReply func(string)) (string, error) {
	payload := map[string]any{"model": model, "messages": c.chatTurns(messages)}
	resp, err := c.postStream(ctx, "chat/completions", payload)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if stream := resp.stream(onReply); stream != nil {
		return stream.completions()
	}
	var completion struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := resp.decode(maxModelResponseBytes, &completion); err != nil {
		return "", err
	}
	if len(completion.Choices) != 1 {
		return "", errors.New("模型响应格式无效")
	}
	choice := completion.Choices[0]
	if choice.FinishReason != "" && choice.FinishReason != "stop" {
		return "", errors.New("模型回复未完成，请重新发送")
	}
	return choice.Message.Content, nil
}
