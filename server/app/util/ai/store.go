package ai

import (
	"cmp"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

const (
	sessionBucket = "\x00ai/sessions"
	messageBucket = "\x00ai/messages"
	cursorBucket  = "\x00ai/cursor"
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

type modelCursor struct {
	Provider     string `json:"provider,omitempty"`
	Endpoint     string `json:"endpoint,omitempty"`
	Model        string `json:"model,omitempty"`
	ResponseID   string `json:"response_id,omitempty"`
	ContextStart uint64 `json:"context_start,omitempty"`
}

// ViewData 读取索引文件中的共享状态。回调期间请直接使用 tx。
func (m *Manager) ViewData(fn func(*bolt.Tx) error) error {
	return m.transaction("", false, fn)
}

// UpdateData 更新索引文件中的共享状态。带 NUL 前缀的 ai/ 桶由管理器维护。
func (m *Manager) UpdateData(fn func(*bolt.Tx) error) error {
	return m.transaction("", true, fn)
}

// Create 创建独立会话。会话摘要与消息分开存放，列出会话时无需扫描消息。
func (m *Manager) Create(title string) (Session, error) {
	now := time.Now().UnixMilli()
	record := Session{ID: rand.Text(), CreatedAt: now, UpdatedAt: now}
	record.setTitle(title)
	err := m.UpdateData(func(tx *bolt.Tx) error {
		sessions, err := tx.CreateBucketIfNotExists([]byte(sessionBucket))
		if err != nil {
			return err
		}
		if sessions.Get([]byte(record.ID)) != nil {
			return errors.New("会话标识冲突")
		}
		return record.save(sessions)
	})
	if err != nil {
		return Session{}, err
	}
	return record, nil
}

// Sessions 返回全部会话摘要，最近更新的排在前面。
func (m *Manager) Sessions() ([]Session, error) {
	list := []Session{}
	err := m.ViewData(func(tx *bolt.Tx) error {
		sessions := tx.Bucket([]byte(sessionBucket))
		if sessions == nil {
			return nil
		}
		return sessions.ForEach(func(_, data []byte) error {
			var s Session
			if err := json.Unmarshal(data, &s); err != nil {
				return err
			}
			list = append(list, s)
			return nil
		})
	})
	slices.SortFunc(list, func(a, b Session) int {
		if diff := cmp.Compare(b.UpdatedAt, a.UpdatedAt); diff != 0 {
			return diff
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return list, err
}

// Session 按 ID 读取会话摘要。
func (m *Manager) Session(id string) (Session, error) {
	var record Session
	err := m.ViewData(func(tx *bolt.Tx) error {
		return record.load(tx.Bucket([]byte(sessionBucket)), id)
	})
	return record, err
}

func (r *Session) load(sessions *bolt.Bucket, id string) error {
	if sessions != nil {
		if data := sessions.Get([]byte(id)); data != nil {
			return json.Unmarshal(data, r)
		}
	}
	return errors.New("会话不存在")
}

func (r *Session) save(sessions *bolt.Bucket) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return sessions.Put([]byte(r.ID), data)
}

// Touch 更新会话活动时间，未命名时使用传入的标题。
func (m *Manager) Touch(id, title string) error {
	return m.updateTitle(id, title, false)
}

// Rename 修改会话标题并更新活动时间，最多保留 80 个字符。
func (m *Manager) Rename(id, title string) error {
	if strings.TrimSpace(title) == "" {
		return errors.New("会话名称不能为空")
	}
	return m.updateTitle(id, title, true)
}

func (m *Manager) updateTitle(id, title string, overwrite bool) error {
	return m.UpdateData(func(tx *bolt.Tx) error {
		sessions := tx.Bucket([]byte(sessionBucket))
		var record Session
		if err := record.load(sessions, id); err != nil {
			return err
		}
		if overwrite || record.Title == "" {
			record.setTitle(title)
		}
		record.UpdatedAt = time.Now().UnixMilli()
		return record.save(sessions)
	})
}

func (s *Session) setTitle(text string) {
	text = strings.TrimSpace(text)
	count := 0
	for pos := range text {
		if count == 80 {
			text = text[:pos]
			break
		}
		count++
	}
	s.Title = strings.Clone(text)
}

func (c *modelCursor) load(tx *bolt.Tx) error {
	if b := tx.Bucket([]byte(cursorBucket)); b != nil {
		if data := b.Get([]byte("model")); data != nil {
			return json.Unmarshal(data, c)
		}
	}
	return nil
}

func (c *modelCursor) save(tx *bolt.Tx) error {
	b, err := tx.CreateBucketIfNotExists([]byte(cursorBucket))
	if err != nil {
		return err
	}
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return b.Put([]byte("model"), data)
}

// History 以时间正序返回 before 之前的消息。before 为 0 时读取最新页。
func (m *Manager) History(id string, before uint64, limit int) ([]Entry, error) {
	if limit < 1 || limit > 100 {
		return nil, errors.New("分页容量应在 1 至 100 之间")
	}
	m.sessionMu.RLock()
	defer m.sessionMu.RUnlock()
	if _, err := m.Session(id); err != nil {
		return nil, err
	}
	return m.history(id, 0, before, limit)
}

// ClearHistory 清空 Chat 的消息和续接游标，保留会话摘要和业务自定义的桶。
func (m *Manager) ClearHistory(id string) error {
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	if _, err := m.Session(id); err != nil {
		return err
	}
	m.mu.Lock()
	active := m.active[id] != nil
	m.mu.Unlock()
	if active {
		return errors.New("会话正在回复，请结束后再操作")
	}
	return m.existingSessionStore(id, true, func(tx *bolt.Tx) error {
		for _, name := range []string{messageBucket, cursorBucket} {
			if err := tx.DeleteBucket([]byte(name)); err != nil && !errors.Is(err, bolt.ErrBucketNotFound) {
				return err
			}
		}
		return nil
	})
}

// 调用方已读取索引，并通过 sessionMu 或正在进行的 Chat 排除分库删除。
func (m *Manager) existingSessionStore(id string, write bool, fn func(*bolt.Tx) error) error {
	path, err := m.sessionPath(id)
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil // 只有索引的会话尚无消息或游标。
		}
		return err
	}
	return m.sessionStore(id, write, fn)
}

func (m *Manager) history(id string, start, before uint64, limit int) ([]Entry, error) {
	entries := []Entry{}
	err := m.existingSessionStore(id, false, func(tx *bolt.Tx) error {
		messages := tx.Bucket([]byte(messageBucket))
		if messages == nil {
			return nil
		}
		entries = make([]Entry, 0, min(uint64(limit), messages.Sequence()))
		c := messages.Cursor()
		key, raw := c.Last()
		if before != 0 && key != nil && binary.BigEndian.Uint64(key) >= before {
			c.Seek(binary.BigEndian.AppendUint64(nil, before))
			key, raw = c.Prev()
		}
		for key != nil && len(entries) < limit {
			seq := binary.BigEndian.Uint64(key)
			if seq < start {
				break
			}
			entry := Entry{Seq: seq}
			if err := json.Unmarshal(raw, &entry.Message); err != nil {
				return err
			}
			entries = append(entries, entry)
			key, raw = c.Prev()
		}
		return nil
	})
	slices.Reverse(entries)
	return entries, err
}

// appendTurn 将两条消息和模型续接游标放入同一事务，失败时整轮回滚。
func (m *Manager) appendTurn(id string, cursor modelCursor, config Config, prompt string, result Response) error {
	return m.sessionStore(id, true, func(tx *bolt.Tx) error {
		messages, err := tx.CreateBucketIfNotExists([]byte(messageBucket))
		if err != nil {
			return err
		}
		if cursor.Endpoint != config.BaseURL || cursor.Provider != config.Provider {
			cursor.ContextStart = messages.Sequence() + 1
		}
		for _, message := range []Message{{Role: "user", Content: prompt}, {Role: "assistant", Content: result.Text}} {
			data, err := json.Marshal(message)
			if err != nil {
				return err
			}
			seq, err := messages.NextSequence()
			if err != nil {
				return err
			}
			if err := messages.Put(binary.BigEndian.AppendUint64(nil, seq), data); err != nil {
				return err
			}
		}
		cursor.Provider, cursor.Endpoint, cursor.Model, cursor.ResponseID = config.Provider, config.BaseURL, config.Model, result.ID
		return cursor.save(tx)
	})
}
