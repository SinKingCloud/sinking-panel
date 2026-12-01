package ai

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	bolt "go.etcd.io/bbolt"
)

type localStorage struct {
	mu         sync.Mutex
	indexPath  string
	sessionDir string
	shards     map[string]*sessionFile
	idle       *sessionFile
	db         *bolt.DB
}

func newLocalStorage(directory, filename string) (*localStorage, error) {
	const defaultFilename = "conversations.data"
	if filename == "" {
		filename = defaultFilename
	}
	if strings.EqualFold(filename, "sessions") || strings.HasSuffix(strings.ToLower(filename), ".sessions") {
		return nil, errors.New("索引文件名与会话目录冲突")
	}
	if strings.TrimSpace(directory) == "" || !filepath.IsLocal(filename) || filename == "." ||
		filepath.Base(filename) != filename || strings.ContainsAny(filename, `/\:<>"|?*`) ||
		strings.IndexFunc(filename, unicode.IsControl) >= 0 || strings.TrimRight(filename, " .") != filename {
		return nil, errors.New("请指定数据目录和有效的索引文件名")
	}
	indexPath := filepath.Join(directory, filename)
	sessionDir := indexPath + ".sessions"
	if filename == defaultFilename {
		sessionDir = filepath.Join(directory, "sessions")
	}
	return &localStorage{indexPath: indexPath, sessionDir: sessionDir, shards: make(map[string]*sessionFile)}, nil
}

func (m *localStorage) close() {
	for _, file := range m.shards {
		_ = file.db.Close()
	}
	if m.db != nil {
		_ = m.db.Close()
	}
}

type sessionFile struct {
	id    string
	path  string
	users int
	mu    sync.Mutex
	db    *bolt.DB
	err   error
}

func (m *localStorage) sessionPath(id string) (string, error) {
	if id == "" || len(id) > 128 || !filepath.IsLocal(id) || strings.IndexFunc(id, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_')
	}) >= 0 {
		return "", errors.New("会话标识无效")
	}
	return filepath.Join(m.sessionDir, id+".data"), nil
}

// openIndex 在首次访问时打开索引。已迁移的文件只需一个读事务。
func (m *localStorage) openIndex() (*bolt.DB, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.db != nil {
		return m.db, nil
	}
	if err := os.MkdirAll(m.sessionDir, 0700); err != nil {
		return nil, err
	}
	db, err := bolt.Open(m.indexPath, 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, fmt.Errorf("打开会话索引失败: %w", err)
	}
	var indexed bool
	err = db.View(func(tx *bolt.Tx) error {
		indexed = tx.Bucket([]byte(orderBucket)) != nil
		return nil
	})
	if err == nil && !indexed {
		err = db.Update(func(tx *bolt.Tx) error {
			order, err := tx.CreateBucket([]byte(orderBucket))
			if err != nil {
				return err
			}
			sessions := tx.Bucket([]byte(sessionBucket))
			if sessions == nil {
				return nil
			}
			return sessions.ForEach(func(_, raw []byte) error {
				var record Session
				if err := json.Unmarshal(raw, &record); err != nil {
					return err
				}
				return order.Put(record.orderKey(), nil)
			})
		})
	}
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("初始化会话排序索引失败: %w", err)
	}
	m.db = db
	return db, nil
}

func (m *localStorage) indexStore(write bool, fn func(*bolt.Tx) error) error {
	db, err := m.openIndex()
	if err != nil {
		return err
	}
	if write {
		return db.Update(fn)
	}
	return db.View(fn)
}

// acquire 复用已打开的会话。只在首次访问分库时检查路径。
func (m *localStorage) acquire(id string) (*sessionFile, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	file := m.shards[id]
	if file == nil {
		path, err := m.sessionPath(id)
		if err != nil {
			return nil, err
		}
		file = &sessionFile{id: id, path: path}
		m.shards[id] = file
	} else if m.idle == file {
		m.idle = nil
	}
	file.users++
	return file, nil
}

func (m *localStorage) release(file *sessionFile) {
	m.mu.Lock()
	defer m.mu.Unlock()
	file.users--
	if file.users != 0 {
		return
	}
	if file.db == nil {
		delete(m.shards, file.id)
		return
	}
	// 只保留最近使用的空闲分库，释放其他分库的句柄与内存映射。
	if old := m.idle; old != nil {
		_ = old.db.Close()
		delete(m.shards, old.id)
	}
	m.idle = file
}

type sessionMode uint8

const (
	readSession   sessionMode = iota
	updateSession             // 分库不存在时跳过。
	writeSession              // 按需创建分库。
)

// open 同一分库共享打开结果。等待文件锁时，其他分库仍可用。
func (file *sessionFile) open(mode sessionMode) (*bolt.DB, error) {
	file.mu.Lock()
	defer file.mu.Unlock()
	if file.db == nil && file.err == nil {
		opts := bolt.Options{Timeout: time.Second}
		if mode != writeSession {
			opts.OpenFile = func(path string, flag int, perm os.FileMode) (*os.File, error) {
				return os.OpenFile(path, flag&^os.O_CREATE, perm)
			}
		}
		file.db, file.err = bolt.Open(file.path, 0600, &opts)
		if mode != writeSession && errors.Is(file.err, os.ErrNotExist) {
			file.err = nil // 空会话只有索引，首条消息仍可创建分库。
		}
	}
	return file.db, file.err
}

func (m *localStorage) sessionStore(id string, mode sessionMode, fn func(*bolt.Tx) error) error {
	file, err := m.acquire(id)
	if err != nil {
		return err
	}
	defer m.release(file)
	db, err := file.open(mode)
	if err != nil {
		return fmt.Errorf("打开会话文件失败: %w", err)
	}
	if db == nil {
		return nil
	}
	if mode == readSession {
		return db.View(fn)
	}
	return db.Update(fn)
}

// delete 在持有管理器存储写锁时删除会话。以索引中的精确 ID 定位分库。
func (m *localStorage) delete(id string) error {
	path, err := m.sessionPath(id)
	if err != nil {
		return err
	}
	return m.indexStore(true, func(tx *bolt.Tx) error {
		sessions := tx.Bucket([]byte(sessionBucket))
		if sessions == nil {
			return nil
		}
		raw := sessions.Get([]byte(id))
		if raw == nil {
			return nil
		}
		var record Session
		if err := json.Unmarshal(raw, &record); err != nil {
			return err
		}
		if err := tx.Bucket([]byte(orderBucket)).Delete(record.orderKey()); err != nil {
			return err
		}
		if file := m.shards[id]; file != nil {
			if err := file.db.Close(); err != nil {
				return err
			}
			delete(m.shards, id)
			m.idle = nil
		}
		if err := sessions.Delete([]byte(id)); err != nil {
			return err
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	})
}
