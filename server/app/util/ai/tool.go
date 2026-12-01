package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/schema"
)

// NewTool 根据业务函数的输入类型生成工具参数定义，自动解码入参并编码返回值。
func NewTool[I, O any](name, description string, run func(context.Context, I) (O, error), opts ...utils.Option) (tool.InvokableTool, error) {
	if name == "" || run == nil {
		return nil, errors.New("工具名称及执行方法不能为空")
	}
	return utils.InferTool(name, description, run, opts...)
}

// NewStreamTool 注册分段返回结果的业务函数。模型通过同一工具循环消费结果。
func NewStreamTool[I, O any](name, description string, run func(context.Context, I) (*schema.StreamReader[O], error), opts ...utils.Option) (tool.StreamableTool, error) {
	if name == "" || run == nil {
		return nil, errors.New("工具名称及执行方法不能为空")
	}
	return utils.InferStreamTool(name, description, run, opts...)
}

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
