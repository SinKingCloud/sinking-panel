// Package ai 提供独立的模型客户端和基于目录的多会话管理器。
package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/cloudwego/eino/adk"
	bolt "go.etcd.io/bbolt"
)

// ContextProvider 为调用方明确选定的能力提供本轮上下文。
type ContextProvider func(ctx context.Context, sessionID, prompt string) (string, error)

// ChatOptions 仅作用于当前请求，OnText 可用于实时展示已生成的文本。
type ChatOptions struct {
	Instructions string
	Capabilities []string
	Tools        []Tool               // 注册本轮可由模型调用的工具。
	RunOptions   []adk.AgentRunOption // 原样传给 Eino Runner，例如会话变量和回调。
	OnText       func(string)
}

// Manager 管理模型连接、对话存储和可选能力。每个索引文件由一个实例持有。
type Manager struct {
	mu           sync.Mutex
	sessionMu    sync.RWMutex // 删除会话时，跨索引和分库的操作需要一起完成。
	directory    string
	filename     string
	sessionDir   string // 首次打开索引时确定，供所有会话文件复用。
	shards       map[string]*sessionFile
	idle         *sessionFile
	transactions sync.WaitGroup
	openError    error
	db           *bolt.DB
	closed       bool
	client       *Client
	capabilities map[string]ContextProvider
	active       map[string]context.CancelFunc
}

// NewManager 使用指定目录存储会话。可选文件名指定索引文件及对应的会话目录。
func NewManager(directory string, filename ...string) *Manager {
	m := &Manager{
		directory:    directory,
		filename:     "conversations.data",
		shards:       make(map[string]*sessionFile),
		capabilities: make(map[string]ContextProvider),
		active:       make(map[string]context.CancelFunc),
	}
	switch len(filename) {
	case 0:
	case 1:
		if filename[0] != "" {
			m.filename = filename[0]
		}
	default:
		m.openError = errors.New("只能指定一个会话索引文件名")
	}
	return m
}

// SetConfig 更新之后新请求使用的模型连接。密钥只存于内存。
func (m *Manager) SetConfig(config Config) error {
	client := NewClient(config)
	if client.err != nil {
		return client.err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("会话管理器已关闭")
	}
	m.client = client
	return nil
}

// Register 注册可供 ChatOptions.Capabilities 选择的命名上下文能力。
func (m *Manager) Register(name string, provider ContextProvider) error {
	name = strings.TrimSpace(name)
	if name == "" || provider == nil {
		return errors.New("请指定能力名称及实现")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("会话管理器已关闭")
	}
	if _, ok := m.capabilities[name]; ok {
		return fmt.Errorf("能力 %q 已注册", name)
	}
	m.capabilities[name] = provider
	return nil
}

// Chat 发送一条消息，成功后将问答一并写入会话。不同会话可同时请求。
func (m *Manager) Chat(ctx context.Context, id, prompt string, options ...ChatOptions) (string, error) {
	if strings.TrimSpace(prompt) == "" {
		return "", errors.New("消息不能为空")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(options) > 1 {
		return "", errors.New("只能传入一个 ChatOptions")
	}
	var opts ChatOptions
	if len(options) > 0 {
		opts = options[0]
	}

	m.mu.Lock()
	client := m.client
	if m.closed {
		m.mu.Unlock()
		return "", errors.New("会话管理器已关闭")
	}
	if client == nil || client.endpoint == nil {
		m.mu.Unlock()
		return "", errors.New("请先设置模型连接")
	}
	if _, ok := m.active[id]; ok {
		m.mu.Unlock()
		return "", errors.New("当前会话正在回复")
	}
	providers := make([]ContextProvider, 0, len(opts.Capabilities))
	for _, name := range opts.Capabilities {
		provider := m.capabilities[name]
		if provider == nil {
			m.mu.Unlock()
			return "", fmt.Errorf("未注册的能力 %q", name)
		}
		providers = append(providers, provider)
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

	m.sessionMu.RLock()
	_, err := m.Session(id)
	m.sessionMu.RUnlock()
	if err != nil {
		return "", err
	}
	var cursor modelCursor
	if err := m.existingSessionStore(id, false, cursor.load); err != nil {
		return "", err
	}
	messages := make([]Message, 0, len(providers)+1)
	for i, provider := range providers {
		info, err := provider(ctx, id, prompt)
		if err != nil {
			return "", fmt.Errorf("读取能力 %q 失败: %w", opts.Capabilities[i], err)
		}
		if info != "" {
			messages = append(messages, Message{Role: "user", Content: opts.Capabilities[i] + "\n" + info})
		}
	}
	messages = append(messages, Message{Role: "user", Content: prompt})
	config := client.config
	req := Request{
		Messages:     messages,
		Instructions: opts.Instructions,
		OnText:       opts.OnText,
		Tools:        opts.Tools,
	}
	if cursor.Endpoint == config.BaseURL && cursor.Provider == config.Provider {
		if cursor.Model == config.Model {
			req.PreviousID = cursor.ResponseID
			req.OnExpired = func() error {
				cursor.ResponseID = ""
				return m.sessionStore(id, true, cursor.save)
			}
		}
		// 支持游标的服务只发送本轮；切换模型或使用无状态服务时才读取近期消息。
		req.History = func() ([]Message, error) {
			entries, err := m.history(id, cursor.ContextStart, 0, 32)
			if err != nil {
				return nil, err
			}
			history := make([]Message, 0, len(entries)+len(messages))
			for _, entry := range entries {
				history = append(history, entry.Message)
			}
			return append(history, messages...), nil
		}
	}
	result, err := client.Complete(ctx, req, opts.RunOptions...)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := m.Touch(id, prompt); err != nil {
		return "", err
	}
	if err := m.appendTurn(id, cursor, config, prompt, result); err != nil {
		return "", err
	}
	return result.Text, nil
}

// Close 取消进行中的模型请求并释放文件。可重复调用。
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	m.client = nil
	m.capabilities = nil
	for _, cancel := range m.active {
		cancel()
	}
	m.mu.Unlock()
	m.transactions.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.idle = nil
	for id, file := range m.shards {
		_ = file.db.Close()
		delete(m.shards, id)
	}
	if m.db != nil {
		_ = m.db.Close()
		m.db = nil
	}
}
