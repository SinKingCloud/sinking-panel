package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
)

// AgentTool 将业务函数注册为模型原生工具。Parameters 的键是必填字符串参数名，值是说明。
type AgentTool struct {
	Name        string
	Description string
	Parameters  map[string]string
	Run         func(context.Context, map[string]string) (string, error)
}

// Info 返回 Eino 的工具定义，AgentTool 也可直接交给原生 ADK。
func (t AgentTool) Info(context.Context) (*schema.ToolInfo, error) {
	if t.Name == "" || t.Run == nil {
		return nil, errors.New("工具名称及执行方法不能为空")
	}
	params := make(map[string]*schema.ParameterInfo, len(t.Parameters))
	for key, desc := range t.Parameters {
		params[key] = &schema.ParameterInfo{Type: schema.String, Desc: desc, Required: true}
	}
	return &schema.ToolInfo{Name: t.Name, Desc: t.Description, ParamsOneOf: schema.NewParamsOneOfByParams(params)}, nil
}

// InvokableRun 校验模型提供的参数并调用业务函数。
func (t AgentTool) InvokableRun(ctx context.Context, arguments string, _ ...tool.Option) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var args map[string]string
	if err := json.Unmarshal([]byte(arguments), &args); err != nil || len(args) != len(t.Parameters) {
		return "", fmt.Errorf("工具 %s 参数不匹配", t.Name)
	}
	for name := range t.Parameters {
		if _, ok := args[name]; !ok {
			return "", fmt.Errorf("工具 %s 缺少参数 %s", t.Name, name)
		}
	}
	text, err := t.Run(ctx, args)
	if len(text) > maxModelResponseBytes && err == nil {
		return "", errors.New("工具输出超出大小限制")
	}
	return text, err
}

// RunAgent 使用真实的工具调用协议执行一轮对话。工具按模型给出的顺序执行。
func (c *Client) RunAgent(ctx context.Context, req Request, options ...adk.AgentRunOption) (Response, error) {
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	turn := &agentTurn{client: c, name: req.Model, chat: c.chatOnly.Load(), previous: req.PreviousID, onText: req.OnText}
	load := func() ([]*schema.AgenticMessage, error) { return c.agentMessages(req.Messages) }
	if req.History != nil {
		turn.history = sync.OnceValues(func() ([]*schema.AgenticMessage, error) {
			messages, err := req.History()
			if err != nil {
				return nil, err
			}
			return c.agentMessages(messages)
		})
	} else if turn.previous == "" {
		turn.history = sync.OnceValues(load)
	}
	if turn.previous == "" || turn.chat || c.config.Provider == "anthropic" {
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
	if req.Instructions != "" {
		turn.instructions = 1
		messages = append([]*schema.AgenticMessage{schema.SystemAgenticMessage(req.Instructions)}, messages...)
	}
	names := make(map[string]bool, len(req.Tools))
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
	agent, err := adk.NewTypedChatModelAgent(ctx, &adk.TypedChatModelAgentConfig[*schema.AgenticMessage]{
		Name: "assistant", Model: turn, MaxIterations: 12,
		ToolsConfig: adk.ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: req.Tools, ExecuteSequentially: true}},
	})
	if err != nil {
		return Response{}, err
	}
	runner := adk.NewTypedRunner(adk.TypedRunnerConfig[*schema.AgenticMessage]{Agent: agent, EnableStreaming: req.OnText != nil})
	events := runner.Run(ctx, messages, options...)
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
		result.ID = ""
	}
	result.Text = result.VisibleText()
	if strings.TrimSpace(result.Text) == "" {
		return Response{}, errors.New("模型回复为空")
	}
	if turn.expanded && req.PreviousID != "" && req.OnExpired != nil {
		if err := req.OnExpired(); err != nil {
			return Response{}, err
		}
	}
	return result, nil
}
