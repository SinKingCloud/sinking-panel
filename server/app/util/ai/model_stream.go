package ai

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"strings"
)

// visibleText 返回可展示的正文，过滤模型内嵌的思考区块。
func (r Response) visibleText() string {
	var prefix textPrefix
	text := prefix.stripThinking(r.Text)
	// 最终答复可能保留在会话中。短正文独立存储后，大段隐藏前缀即可释放。
	if removed := len(r.Text) - len(text); removed >= 4<<10 && removed > len(text) {
		return strings.Clone(text)
	}
	return text
}

// 每个流单独保存已过滤的位置，跨分片的结束标签最多重看一个标签的长度。
type textPrefix struct {
	offset  int
	closing string
}

// visible 接收同一条回复逐步增长的正文快照。
func (p *textPrefix) visible(raw string) string {
	text := p.stripThinking(raw)
	// 开始标签可能跨分片，到下一片再判断。最终正文中的单独 "<" 则应保留。
	if strings.HasPrefix("<think>", text) || strings.HasPrefix("<analysis>", text) {
		return ""
	}
	return text
}

func (p *textPrefix) stripThinking(raw string) string {
	for {
		if p.closing != "" {
			end := strings.Index(raw[p.offset:], p.closing)
			if end < 0 {
				p.offset = max(p.offset, len(raw)-len(p.closing)+1)
				return ""
			}
			p.offset += end + len(p.closing)
			p.closing = ""
		}
		content := strings.TrimLeft(raw[p.offset:], " \r\n\t")
		p.offset = len(raw) - len(content)
		switch {
		case strings.HasPrefix(content, "<think>"):
			p.closing = "</think>"
		case strings.HasPrefix(content, "<analysis>"):
			p.closing = "</analysis>"
		default:
			return content
		}
	}
}

// responseStream 读取 OpenAI 和 Anthropic 的 SSE 响应并发布文本快照。
type responseStream struct {
	body   io.Reader
	onText func(string)
}

// appendText 发布累积正文，元信息和空文本不会触发回调。
func (s responseStream) appendText(text *strings.Builder, delta string) error {
	if len(delta) > maxModelResponseBytes-text.Len() {
		return errors.New("模型回复超出大小限制")
	}
	if delta != "" {
		text.WriteString(delta)
		if s.onText != nil {
			s.onText(text.String())
		}
	}
	return nil
}

func (s responseStream) completions() (string, error) {
	var content strings.Builder
	stopped := false
	type completionChoice struct {
		Index int `json:"index"`
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	}
	type completionChunk struct {
		Error   json.RawMessage    `json:"error"`
		Choices []completionChoice `json:"choices"`
	}
	var chunk completionChunk
	var choices [1]completionChoice
	for data, err := range s.events() {
		if err != nil {
			return "", err
		}
		if string(data) == "[DONE]" {
			return content.String(), nil
		}
		// 正常事件只有一个选项；清空可选字段，避免沿用上一片的正文和停止原因。
		choices[0] = completionChoice{}
		chunk = completionChunk{Choices: choices[:0]}
		if json.Unmarshal(data, &chunk) != nil || chunk.Error != nil && string(chunk.Error) != "null" || len(chunk.Choices) > 1 {
			return "", errors.New("模型返回了无效的流式响应")
		}
		if len(chunk.Choices) == 0 {
			continue // 使用量等元信息
		}
		choice := chunk.Choices[0]
		if choice.Index != 0 || stopped || choice.FinishReason != "" && choice.FinishReason != "stop" {
			return "", errors.New("模型回复未完成，请重新发送")
		}
		stopped = choice.FinishReason == "stop"
		if err := s.appendText(&content, choice.Delta.Content); err != nil {
			return "", err
		}
	}
	if !stopped {
		return "", errors.New("模型回复中途断开，请重新发送")
	}
	return content.String(), nil
}

// events 解析标准 SSE data 行，同时限制单个事件与整个响应的大小。
func (s responseStream) events() iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		const maxEvent = 1 << 20
		reader := &io.LimitedReader{R: s.body, N: 8 << 20}
		scanner := bufio.NewScanner(reader)
		scanner.Buffer(make([]byte, 4096), maxEvent)
		var event bytes.Buffer
		for scanner.Scan() {
			line := scanner.Bytes()
			if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				if event.Len() > 0 {
					event.WriteByte('\n')
				}
				event.Write(bytes.TrimPrefix(value, []byte(" ")))
				if event.Len() > maxEvent {
					yield(nil, errors.New("模型响应事件超出大小限制"))
					return
				}
			}
			if len(line) == 0 && event.Len() > 0 {
				if !yield(event.Bytes(), nil) {
					return
				}
				event.Reset()
			}
		}
		if err := scanner.Err(); err != nil {
			yield(nil, err)
		} else if reader.N == 0 {
			yield(nil, errors.New("模型响应超出大小限制"))
		}
	}
}
