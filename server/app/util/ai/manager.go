// Package ai 提供模型客户端、多会话存储和 Eino 智能体。
package ai

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/adk/middlewares/skill"
)

// ManagerOptions 配置模型、可复用的能力和会话存储。未提供 Storage 时使用本地目录。
type ManagerOptions struct {
	Client    *Client
	Directory string
	Filename  string
	Storage   *Storage
	Tools     []Tool
	Skills    skill.Backend
}

// ChatRequest 描述有会话存储的一轮对话。Context 只用于本轮请求。
type ChatRequest struct {
	Prompt       string
	UseAgent     bool    // 无工具时也可使用 Eino ADK。
	Client       *Client // 为空时使用管理器的默认客户端。
	Model        string  // 为空时使用该客户端的默认模型。
	Instructions string
	Context      []Message
	Tools        []Tool               // 注册本轮可由模型调用的工具。
	Skills       skill.Backend        // 指定本轮技能目录，留空时使用管理器的默认目录。
	RunOptions   []adk.AgentRunOption // 原样传给 Eino Runner，例如会话变量和回调。
	OnText       func(string)         // 接收目前已生成的公开正文。
}

// Manager 管理会话和历史。同一个本地索引文件由一个实例持有。
type Manager struct {
	mu      sync.RWMutex // 读写会话时共享，清理文件与关闭时独占。
	local   *localStorage
	storage Storage
	tools   []Tool
	skills  skill.Backend
	client  *Client
	active  map[string]context.CancelFunc
}

// NewManager 创建会话管理器。本地文件在首次访问时打开。
func NewManager(options ManagerOptions) (*Manager, error) {
	if options.Client != nil && options.Client.endpoint == nil {
		return nil, errors.New("默认模型客户端无效")
	}
	m := &Manager{
		client: options.Client,
		tools:  slices.Clone(options.Tools),
		skills: options.Skills,
		active: make(map[string]context.CancelFunc),
	}
	if options.Storage != nil {
		m.storage = *options.Storage
		return m, nil
	}
	local, err := newLocalStorage(options.Directory, options.Filename)
	if err != nil {
		return nil, err
	}
	m.local = local
	m.storage = Storage{
		Create:       local.create,
		Session:      local.session,
		Sessions:     local.sessions,
		Rename:       func(id, title string) error { return local.updateTitle(id, title, true) },
		History:      local.history,
		ClearHistory: local.clearHistory,
		Delete:       local.delete,
	}
	return m, nil
}

// Chat 发送一条消息，成功后将问答一并写入会话。不同会话可同时请求。
func (m *Manager) Chat(ctx context.Context, id string, request ChatRequest) (string, error) {
	if strings.TrimSpace(request.Prompt) == "" {
		return "", errors.New("消息不能为空")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	m.mu.Lock()
	if m.active == nil {
		m.mu.Unlock()
		return "", errors.New("会话管理器已关闭")
	}
	client := request.Client
	if client == nil {
		client = m.client
	}
	if client == nil || client.endpoint == nil {
		m.mu.Unlock()
		return "", errors.New("请提供有效的模型客户端")
	}
	model, err := client.config.modelName(request.Model)
	if err != nil {
		m.mu.Unlock()
		return "", err
	}
	if _, ok := m.active[id]; ok {
		m.mu.Unlock()
		return "", errors.New("当前会话正在回复")
	}
	if m.local == nil && (m.storage.Load == nil || m.storage.Save == nil) {
		m.mu.Unlock()
		return "", errors.New("对话存储需同时配置 Load 和 Save")
	}
	ctx, cancel := context.WithCancel(ctx)
	m.active[id] = cancel
	m.mu.Unlock()
	defer func() {
		cancel()
		m.mu.Lock()
		delete(m.active, id)
		m.mu.Unlock()
	}()

	req := Request{
		Model:        model,
		Prompt:       request.Prompt,
		Messages:     request.Context,
		Instructions: request.Instructions,
		Tools:        slices.Concat(m.tools, request.Tools),
		Skills:       m.skills,
		UseAgent:     request.UseAgent,
		RunOptions:   request.RunOptions,
		OnText:       request.OnText,
	}
	if request.Skills != nil {
		req.Skills = request.Skills
	}
	save := m.storage.Save
	if m.local == nil {
		req.Memory, err = m.storage.Load(ctx, id)
	} else {
		req.Memory, save, err = m.localChat(ctx, id, client, model)
	}
	if err != nil {
		return "", err
	}
	result, err := client.Chat(ctx, req)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return result.Text, err
	}
	if err := save(ctx, id, request.Prompt, result); err != nil {
		return result.Text, fmt.Errorf("保存模型回复失败: %w", err)
	}
	return result.Text, nil
}

// Close 取消进行中的模型请求并释放文件。可重复调用。
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil {
		return
	}
	m.client = nil
	for _, cancel := range m.active {
		if cancel != nil {
			cancel()
		}
	}
	m.active = nil
	if m.local != nil {
		m.local.close()
	}
}
