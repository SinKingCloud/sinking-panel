package ai

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/adk/middlewares/skill"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
)

// runAgent 使用 Eino 按模型给出的顺序执行工具。
func (c *Client) runAgent(ctx context.Context, req Request) (Response, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	memory := req.Memory
	turn := &agentTurn{client: c, name: req.Model, chat: c.chatOnly.Load(), previous: memory.ResponseID, onText: req.OnText}
	load := func() ([]*schema.AgenticMessage, error) { return c.agentMessages(req.Messages) }
	if memory.LoadHistory != nil {
		turn.history = sync.OnceValues(func() ([]*schema.AgenticMessage, error) {
			messages, err := req.withHistory(ctx)
			if err != nil {
				return nil, err
			}
			return c.agentMessages(messages)
		})
	} else if turn.previous == "" {
		turn.history = sync.OnceValues(load)
	}
	if turn.previous == "" || turn.chat || c.config.Provider == Anthropic {
		turn.previous = ""
		if turn.history != nil {
			load = turn.history
		}
	}
	messages, err := load()
	if err != nil {
		return Response{}, err
	}
	turn.prefix = len(messages)
	if req.Instructions != "" || req.Skills != nil {
		// ADK 将业务指令和技能指令合为一条系统消息，恢复历史时保留它。
		turn.instructions = 1
	}
	config := &adk.TypedChatModelAgentConfig[*schema.AgenticMessage]{
		Name: "assistant", Model: turn, Instruction: req.Instructions, MaxIterations: 12,
		ToolsConfig: adk.ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: req.Tools, ExecuteSequentially: true}},
	}
	names := make(map[string]bool, len(req.Tools))
	if req.Skills != nil {
		handler, err := skill.NewTyped(ctx, &skill.TypedConfig[*schema.AgenticMessage]{Backend: req.Skills})
		if err != nil {
			return Response{}, err
		}
		config.Handlers = []adk.TypedChatModelAgentMiddleware[*schema.AgenticMessage]{handler}
		names["skill"] = true
	}
	for _, t := range req.Tools {
		if t == nil || reflect.ValueOf(t).Kind() == reflect.Pointer && reflect.ValueOf(t).IsNil() {
			return Response{}, errors.New("工具不能为空")
		}
		info, err := t.Info(ctx)
		if err != nil {
			return Response{}, err
		}
		if info == nil || info.Name == "" {
			return Response{}, errors.New("工具名称不能为空")
		}
		if names[info.Name] {
			return Response{}, fmt.Errorf("工具名称重复: %s", info.Name)
		}
		names[info.Name] = true
	}
	agent, err := adk.NewTypedChatModelAgent(ctx, config)
	if err != nil {
		return Response{}, err
	}
	runner := adk.NewTypedRunner(adk.TypedRunnerConfig[*schema.AgenticMessage]{Agent: agent, EnableStreaming: req.OnText != nil})
	events := runner.Run(ctx, messages, req.RunOptions...)
	for {
		event, ok := events.Next()
		if !ok {
			break
		}
		if event.Err != nil {
			if ctx.Err() != nil {
				return Response{}, ctx.Err()
			}
			return Response{}, event.Err
		}
		if event.Output != nil && event.Output.MessageOutput != nil {
			if out := event.Output.MessageOutput; out.IsStreaming {
				// ADK 已持有模型流用于工具循环；释放事件订阅的副本。
				out.MessageStream.Close()
			}
		}
	}
	if ctx.Err() != nil {
		return Response{}, ctx.Err()
	}
	result := turn.result
	if turn.httpState != nil && turn.httpState.noStore.Load() {
		result.ResponseID = ""
	}
	result.Text = result.visibleText()
	if strings.TrimSpace(result.Text) == "" {
		return Response{}, errors.New("模型回复为空")
	}
	if turn.replayThrough > 0 && memory.ResponseID != "" && memory.OnExpired != nil {
		if err := memory.OnExpired(ctx); err != nil {
			return Response{}, err
		}
	}
	return result, nil
}
