package ai

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"

	bolt "go.etcd.io/bbolt"
)

const (
	sessionBucket = "\x00ai/sessions"
	orderBucket   = "\x00ai/session-order"
	messageBucket = "\x00ai/messages"
	cursorBucket  = "\x00ai/cursor"
)

// create 创建独立会话。会话摘要与消息分开存放，列出会话时无需扫描消息。
func (m *localStorage) create(title string) (Session, error) {
	now := time.Now().UnixMilli()
	record := Session{ID: rand.Text(), Title: title, CreatedAt: now, UpdatedAt: now}
	err := m.indexStore(true, func(tx *bolt.Tx) error {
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

// sessions 只读取当前页，游标指向上一页的最后一个排序键。
func (m *localStorage) sessions(cursor string, limit int) (Page[Session, string], error) {
	page := Page[Session, string]{List: []Session{}}
	var after []byte
	if cursor != "" {
		if len(cursor) > base64.RawURLEncoding.EncodedLen(8+128) {
			return page, errors.New("会话分页游标无效")
		}
		key, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil || len(key) <= 8 {
			return page, errors.New("会话分页游标无效")
		}
		if _, err := m.sessionPath(string(key[8:])); err != nil {
			return page, errors.New("会话分页游标无效")
		}
		after = key
	}
	err := m.indexStore(false, func(tx *bolt.Tx) error {
		sessions := tx.Bucket([]byte(sessionBucket))
		c := tx.Bucket([]byte(orderBucket)).Cursor()
		key, _ := c.Seek(after)
		if after != nil && bytes.Equal(key, after) {
			key, _ = c.Next()
		}
		for key != nil {
			var s Session
			if err := s.load(sessions, key[8:]); err != nil {
				return err
			}
			page.List = append(page.List, s)
			last := key
			key, _ = c.Next()
			if len(page.List) == limit {
				if key != nil {
					page.NextCursor = base64.RawURLEncoding.EncodeToString(last)
				}
				break
			}
		}
		return nil
	})
	return page, err
}

// session 按 ID 读取会话摘要。
func (m *localStorage) session(id string) (Session, error) {
	var record Session
	err := m.indexStore(false, func(tx *bolt.Tx) error {
		return record.load(tx.Bucket([]byte(sessionBucket)), []byte(id))
	})
	return record, err
}

func (r *Session) load(sessions *bolt.Bucket, id []byte) error {
	if sessions != nil {
		if data := sessions.Get(id); data != nil {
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
	if err := sessions.Put([]byte(r.ID), data); err != nil {
		return err
	}
	return sessions.Tx().Bucket([]byte(orderBucket)).Put(r.orderKey(), nil)
}

// 时间倒序、ID 升序，保证同一毫秒更新的多个会话也有确定的分页顺序。
func (r *Session) orderKey() []byte {
	key := make([]byte, 8+len(r.ID))
	binary.BigEndian.PutUint64(key, ^uint64(r.UpdatedAt))
	copy(key[8:], r.ID)
	return key
}

func (m *localStorage) updateTitle(id, title string, overwrite bool) error {
	return m.indexStore(true, func(tx *bolt.Tx) error {
		sessions := tx.Bucket([]byte(sessionBucket))
		var record Session
		if err := record.load(sessions, []byte(id)); err != nil {
			return err
		}
		if err := tx.Bucket([]byte(orderBucket)).Delete(record.orderKey()); err != nil {
			return err
		}
		if overwrite {
			record.Title = title
		} else if record.Title == "" {
			record.Title = sessionTitle(title)
		}
		record.UpdatedAt = time.Now().UnixMilli()
		return record.save(sessions)
	})
}

func (c *sessionCursor) load(tx *bolt.Tx) error {
	if b := tx.Bucket([]byte(cursorBucket)); b != nil {
		if data := b.Get([]byte("model")); data != nil {
			return json.Unmarshal(data, c)
		}
	}
	return nil
}

func (c *sessionCursor) save(tx *bolt.Tx) error {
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

// clearHistory 清空 Chat 的消息和续接游标，保留会话摘要和业务自定义的桶。
func (m *localStorage) clearHistory(id string) error {
	if _, err := m.session(id); err != nil {
		return err
	}
	return m.sessionStore(id, updateSession, func(tx *bolt.Tx) error {
		for _, name := range []string{messageBucket, cursorBucket} {
			if err := tx.DeleteBucket([]byte(name)); err != nil && !errors.Is(err, bolt.ErrBucketNotFound) {
				return err
			}
		}
		return nil
	})
}

func (m *localStorage) history(id string, before uint64, limit int) (Page[Entry, uint64], error) {
	if _, err := m.session(id); err != nil {
		return Page[Entry, uint64]{List: []Entry{}}, err
	}
	return m.readHistory(id, 0, before, limit)
}

func (m *localStorage) readHistory(id string, start, before uint64, limit int) (Page[Entry, uint64], error) {
	page := Page[Entry, uint64]{List: []Entry{}}
	err := m.sessionStore(id, readSession, func(tx *bolt.Tx) error {
		messages := tx.Bucket([]byte(messageBucket))
		if messages == nil {
			return nil
		}
		page.List = make([]Entry, 0, min(uint64(limit), messages.Sequence()))
		c := messages.Cursor()
		key, raw := c.Last()
		if before != 0 && key != nil && binary.BigEndian.Uint64(key) >= before {
			c.Seek(binary.BigEndian.AppendUint64(nil, before))
			key, raw = c.Prev()
		}
		for key != nil {
			seq := binary.BigEndian.Uint64(key)
			if seq < start {
				break
			}
			if len(page.List) == limit {
				page.NextCursor = page.List[limit-1].Seq
				break
			}
			entry := Entry{Seq: seq}
			if err := json.Unmarshal(raw, &entry.Message); err != nil {
				return err
			}
			page.List = append(page.List, entry)
			key, raw = c.Prev()
		}
		return nil
	})
	slices.Reverse(page.List)
	return page, err
}

// append 将两条消息和模型续接游标放入同一事务，失败时整轮回滚。
func (m *localStorage) append(id, prompt, answer string, cursor sessionCursor) error {
	return m.sessionStore(id, writeSession, func(tx *bolt.Tx) error {
		messages, err := tx.CreateBucketIfNotExists([]byte(messageBucket))
		if err != nil {
			return err
		}
		if cursor.ContextStart == 0 {
			cursor.ContextStart = messages.Sequence() + 1
		}
		for _, message := range []Message{{Role: "user", Content: prompt}, {Role: "assistant", Content: answer}} {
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
		return cursor.save(tx)
	})
}

// localChat 用模型服务和凭据划定本轮可读取的历史，存储游标由本地实现管理。
func (m *Manager) localChat(ctx context.Context, id string, client *Client, model string) (Memory, func(context.Context, string, string, Response) error, error) {
	withFile := func(ctx context.Context, fn func(*localStorage) error) error {
		return m.withStorage(func(_ *Storage) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			return fn(m.local)
		})
	}
	var cursor sessionCursor
	if err := withFile(ctx, func(s *localStorage) error {
		if _, err := s.session(id); err != nil {
			return err
		}
		return s.sessionStore(id, readSession, cursor.load)
	}); err != nil {
		return Memory{}, nil, err
	}
	config := client.config
	credential := sha256.Sum256([]byte(config.APIKey))
	credentialID := hex.EncodeToString(credential[:])
	sameAccount := cursor.Endpoint == config.BaseURL && cursor.Provider == config.Provider && cursor.CredentialID == credentialID
	var memory Memory
	if sameAccount {
		memory.LoadHistory = func(ctx context.Context) ([]Message, error) {
			var messages []Message
			err := withFile(ctx, func(s *localStorage) error {
				page, err := s.readHistory(id, cursor.ContextStart, 0, 32)
				if err != nil {
					return err
				}
				messages = make([]Message, 0, len(page.List))
				for _, entry := range page.List {
					messages = append(messages, entry.Message)
				}
				return nil
			})
			return messages, err
		}
		if cursor.Model == model && cursor.ResponseID != "" {
			memory.ResponseID = cursor.ResponseID
			memory.OnExpired = func(ctx context.Context) error {
				expired := cursor
				expired.ResponseID = ""
				return withFile(ctx, func(s *localStorage) error { return s.sessionStore(id, writeSession, expired.save) })
			}
		}
	} else {
		cursor.ContextStart = 0
	}
	save := func(ctx context.Context, id, prompt string, reply Response) error {
		cursor.Provider = config.Provider
		cursor.Endpoint = config.BaseURL
		cursor.Model = model
		cursor.CredentialID = credentialID
		cursor.ResponseID = reply.ResponseID
		return withFile(ctx, func(s *localStorage) error {
			if err := s.updateTitle(id, prompt, false); err != nil {
				return err
			}
			return s.append(id, prompt, reply.Text, cursor)
		})
	}
	return memory, save, nil
}
