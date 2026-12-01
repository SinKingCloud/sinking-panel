package ai

import (
	"errors"
	"mime"
	"strings"

	"github.com/cloudwego/eino/schema"
)

// inputTurn 中纯文本保留为字符串，图文混合时按原顺序保存为 Eino 内容块。
type inputTurn struct {
	role   string
	text   string
	blocks []*schema.ContentBlock
}

// 附件、执行记录和当前提问可以各占一条 user 消息。部分网关要求角色交替。
func inputTurns(messages []Message, mergeUsers bool) ([]inputTurn, error) {
	turns := make([]inputTurn, 0, len(messages))
	for len(messages) > 0 {
		count := 1
		if mergeUsers && messages[0].Role == "user" {
			for count < len(messages) && messages[count].Role == "user" {
				count++
			}
		}
		group := messages[:count]
		messages = messages[count:]
		turn := inputTurn{role: group[0].Role}
		var texts []string
		for _, msg := range group {
			texts = append(texts, msg.Content)
			if len(msg.Images) == 0 {
				continue
			}
			if turn.role != "user" {
				return nil, errors.New("只有用户消息可以包含图片")
			}
			if joined := strings.Join(texts, "\n\n"); strings.TrimSpace(joined) != "" {
				turn.blocks = append(turn.blocks, schema.NewContentBlock(&schema.UserInputText{Text: joined}))
			}
			texts = texts[:0]
			for _, image := range msg.Images {
				mediaType, _, err := mime.ParseMediaType(image.MIMEType)
				if err != nil || !strings.HasPrefix(mediaType, "image/") || mediaType == "image/*" || image.Data == "" {
					return nil, errors.New("图片缺少数据或图片 MIME 类型")
				}
				turn.blocks = append(turn.blocks, schema.NewContentBlock(&schema.UserInputImage{
					Base64Data: image.Data, MIMEType: mediaType, Detail: schema.ImageURLDetailAuto,
				}))
			}
		}
		joined := strings.Join(texts, "\n\n")
		if len(turn.blocks) == 0 {
			turn.text = joined
		} else if strings.TrimSpace(joined) != "" {
			turn.blocks = append(turn.blocks, schema.NewContentBlock(&schema.UserInputText{Text: joined}))
		}
		turns = append(turns, turn)
	}
	return turns, nil
}

type wireMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

// 非 Agent 请求使用与 SDK 相同的内容块，分别编码为三个接口的 input 格式。
func wireMessages(messages []Message, path string) ([]wireMessage, error) {
	turns, err := inputTurns(messages, path != "responses")
	if err != nil {
		return nil, err
	}
	out := make([]wireMessage, 0, len(turns))
	for _, turn := range turns {
		msg := wireMessage{Role: turn.role, Content: turn.text}
		if len(turn.blocks) > 0 {
			parts := make([]map[string]any, 0, len(turn.blocks))
			for _, block := range turn.blocks {
				if text := block.UserInputText; text != nil {
					kind := "text"
					if path == "responses" {
						kind = "input_text"
					}
					parts = append(parts, map[string]any{"type": kind, "text": text.Text})
					continue
				}
				img := block.UserInputImage
				if path == "messages" {
					parts = append(parts, map[string]any{"type": "image", "source": map[string]string{
						"type": "base64", "media_type": img.MIMEType, "data": img.Base64Data,
					}})
					continue
				}
				url := "data:" + img.MIMEType + ";base64," + img.Base64Data
				if path == "responses" {
					parts = append(parts, map[string]any{"type": "input_image", "image_url": url, "detail": "auto"})
				} else {
					parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]string{"url": url}})
				}
			}
			msg.Content = parts
		}
		out = append(out, msg)
	}
	return out, nil
}
