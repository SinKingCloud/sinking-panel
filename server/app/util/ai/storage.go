package ai

import (
	"context"
	"errors"
	"strings"
)

// Session 是会话列表摘要，时间为 Unix 毫秒。
type Session struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
}

// Entry 是一条已完成对话的消息，Seq 可作为 History 的分页游标。
type Entry struct {
	Seq uint64 `json:"seq"`
	Message
}

// Page 保存一页记录。NextCursor 为零值表示已读完。
type Page[T any, C string | uint64] struct {
	List       []T `json:"list"`
	NextCursor C   `json:"next_cursor,omitempty"`
}

// Storage 将 Manager 接到业务已有的会话仓储。只绑定业务需要的操作。
// Chat 使用 Load 和 Save；Save 应在同一事务中写入问答和续接信息。
type Storage struct {
	Load         func(ctx context.Context, id string) (Memory, error)
	Save         func(ctx context.Context, id, prompt string, reply Response) error
	Create       func(title string) (Session, error)
	Session      func(id string) (Session, error)
	Sessions     func(cursor string, limit int) (Page[Session, string], error)
	Rename       func(id, title string) error
	History      func(id string, before uint64, limit int) (Page[Entry, uint64], error)
	ClearHistory func(id string) error
	Delete       func(id string) error
}

// sessionCursor 记录上游响应和当前模型服务可读取的历史范围。
type sessionCursor struct {
	Provider     string `json:"provider,omitempty"`
	Endpoint     string `json:"endpoint,omitempty"`
	Model        string `json:"model,omitempty"`
	CredentialID string `json:"credential_id,omitempty"` // 模型密钥的摘要，用于区分不同账户。
	ResponseID   string `json:"response_id,omitempty"`
	ContextStart uint64 `json:"context_start,omitempty"`
}

// 本地文件读取期间阻止 Close 回收句柄。业务回调由调用方管理，可自由访问其他服务。
func (m *Manager) withStorage(fn func(*Storage) error) error {
	m.mu.RLock()
	if m.active == nil {
		m.mu.RUnlock()
		return errors.New("会话管理器已关闭")
	}
	if m.local != nil {
		defer m.mu.RUnlock()
	} else {
		m.mu.RUnlock()
	}
	return fn(&m.storage)
}

// Create 创建会话，标题最多保留 80 个 Unicode 码点。
func (m *Manager) Create(title string) (record Session, err error) {
	err = m.withStorage(func(s *Storage) error {
		if s.Create == nil {
			return errors.New("会话存储未配置 Create")
		}
		record, err = s.Create(sessionTitle(title))
		return err
	})
	return
}

// Sessions 按最近更新时间分页，首次查询传空游标，limit 为 1 至 100。
func (m *Manager) Sessions(cursor string, limit int) (page Page[Session, string], err error) {
	if limit < 1 || limit > 100 {
		return page, errors.New("分页容量应在 1 至 100 之间")
	}
	err = m.withStorage(func(s *Storage) error {
		if s.Sessions == nil {
			return errors.New("会话存储未配置 Sessions")
		}
		page, err = s.Sessions(cursor, limit)
		return err
	})
	return
}

// Session 获取指定的会话摘要。
func (m *Manager) Session(id string) (record Session, err error) {
	err = m.withStorage(func(s *Storage) error {
		if s.Session == nil {
			return errors.New("会话存储未配置 Session")
		}
		record, err = s.Session(id)
		return err
	})
	return
}

func sessionTitle(text string) string {
	text = strings.TrimSpace(text)
	count := 0
	for pos := range text {
		if count == 80 {
			text = text[:pos]
			break
		}
		count++
	}
	return strings.Clone(text)
}

// Rename 修改会话标题并更新活动时间。
func (m *Manager) Rename(id, title string) error {
	if strings.TrimSpace(title) == "" {
		return errors.New("会话名称不能为空")
	}
	return m.withStorage(func(s *Storage) error {
		if s.Rename == nil {
			return errors.New("会话存储未配置 Rename")
		}
		return s.Rename(id, sessionTitle(title))
	})
}

// History 从最新一页向前读取，页内按消息序号升序。首次查询传 0，limit 为 1 至 100。
func (m *Manager) History(id string, before uint64, limit int) (page Page[Entry, uint64], err error) {
	if limit < 1 || limit > 100 {
		return page, errors.New("分页容量应在 1 至 100 之间")
	}
	err = m.withStorage(func(s *Storage) error {
		if s.History == nil {
			return errors.New("会话存储未配置 History")
		}
		page, err = s.History(id, before, limit)
		return err
	})
	return
}

// ClearHistory 清除消息和模型续接游标，保留会话。
func (m *Manager) ClearHistory(id string) error {
	return m.reset(id, m.storage.ClearHistory)
}

// Delete 删除会话及关联数据。
func (m *Manager) Delete(id string) error {
	return m.reset(id, m.storage.Delete)
}

func (m *Manager) reset(id string, apply func(string) error) error {
	m.mu.Lock()
	if m.active == nil {
		m.mu.Unlock()
		return errors.New("会话管理器已关闭")
	}
	if _, ok := m.active[id]; ok {
		m.mu.Unlock()
		return errors.New("会话正在使用，请结束后再操作")
	}
	if apply == nil {
		m.mu.Unlock()
		return errors.New("会话存储未配置此操作")
	}
	if m.local != nil {
		defer m.mu.Unlock()
	} else {
		// 释放管理器锁后调用业务仓储，同时保留当前会话的排他标记。
		m.active[id] = nil
		m.mu.Unlock()
		defer func() { m.mu.Lock(); delete(m.active, id); m.mu.Unlock() }()
	}
	return apply(id)
}
