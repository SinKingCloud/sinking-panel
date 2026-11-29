package ai

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	bolt "go.etcd.io/bbolt"
)

type sessionFile struct {
	id    string
	path  string
	users int
	once  sync.Once
	db    *bolt.DB
	err   error
}

func (m *Manager) sessionPath(id string) (string, error) {
	if id == "" || len(id) > 128 || !filepath.IsLocal(id) || strings.IndexFunc(id, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_')
	}) >= 0 {
		return "", errors.New("会话标识无效")
	}
	return filepath.Join(m.sessionDir, id+".data"), nil
}

// openFiles 准备索引和该索引专用的会话目录。
func (m *Manager) openFiles() error {
	name := m.filename
	if strings.EqualFold(name, "sessions") || strings.HasSuffix(strings.ToLower(name), ".sessions") {
		return errors.New("索引文件名与会话目录冲突")
	}
	if m.directory == "" || !filepath.IsLocal(name) || name == "." || filepath.Base(name) != name || strings.ContainsAny(name, `/\:<>"|?*`) || strings.IndexFunc(name, unicode.IsControl) >= 0 || strings.TrimRight(name, " .") != name {
		return errors.New("请指定数据目录和有效的索引文件名")
	}
	path := filepath.Join(m.directory, name)
	dir := path + ".sessions"
	if name == "conversations.data" {
		dir = filepath.Join(m.directory, "sessions")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return fmt.Errorf("打开会话索引失败: %w", err)
	}
	m.db, m.sessionDir = db, dir
	return nil
}

// acquire 登记事务并保留分库，阻止 Close 和空闲回收提前释放句柄。
func (m *Manager) acquire(id string) (*bolt.DB, *sessionFile, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, nil, errors.New("会话管理器已关闭")
	}
	if m.openError != nil {
		return nil, nil, m.openError
	}
	if m.db == nil {
		if err := m.openFiles(); err != nil {
			return nil, nil, err
		}
	}
	var file *sessionFile
	if id != "" {
		file = m.shards[id]
		if file == nil {
			path, err := m.sessionPath(id)
			if err != nil {
				return nil, nil, err
			}
			file = &sessionFile{id: id, path: path}
			m.shards[id] = file
		} else if m.idle == file {
			m.idle = nil
		}
		file.users++
	}
	m.transactions.Add(1)
	return m.db, file, nil
}

func (m *Manager) release(file *sessionFile) {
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

func (m *Manager) transaction(id string, write bool, fn func(*bolt.Tx) error) error {
	db, file, err := m.acquire(id)
	if err != nil {
		return err
	}
	defer m.transactions.Done()
	if file != nil {
		defer m.release(file)
		// 打开同一分库的调用共享结果；等待文件锁期间其他会话仍可使用管理器。
		file.once.Do(func() {
			file.db, file.err = bolt.Open(file.path, 0600, &bolt.Options{Timeout: time.Second})
		})
		if file.err != nil {
			return fmt.Errorf("打开会话文件失败: %w", file.err)
		}
		db = file.db
	}
	if write {
		return db.Update(fn)
	}
	return db.View(fn)
}

func (m *Manager) sessionStore(id string, write bool, fn func(*bolt.Tx) error) error {
	if id == "" {
		return errors.New("会话标识无效")
	}
	return m.transaction(id, write, fn)
}

// ViewSessionData 在指定会话的文件中读取业务数据。
func (m *Manager) ViewSessionData(id string, fn func(*bolt.Tx) error) error {
	m.sessionMu.RLock()
	defer m.sessionMu.RUnlock()
	return m.sessionStore(id, false, fn)
}

// UpdateSessionData 在指定会话的文件中更新业务数据。
func (m *Manager) UpdateSessionData(id string, fn func(*bolt.Tx) error) error {
	m.sessionMu.RLock()
	defer m.sessionMu.RUnlock()
	return m.sessionStore(id, true, fn)
}

// Delete 删除会话索引及分库文件。重复删除安全，正在回复的会话需先结束 Chat。
func (m *Manager) Delete(id string) error {
	return m.removeSessionFile(id, true)
}

// ClearSessionData 清空会话分库，保留索引中的名称和时间。下次写入时再创建文件。
func (m *Manager) ClearSessionData(id string) error {
	return m.removeSessionFile(id, false)
}

func (m *Manager) removeSessionFile(id string, deleteIndex bool) error {
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	return m.transaction("", deleteIndex, func(tx *bolt.Tx) error {
		path, err := m.sessionPath(id)
		if err != nil {
			return err
		}
		sessions := tx.Bucket([]byte(sessionBucket))
		if sessions == nil || sessions.Get([]byte(id)) == nil {
			if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
				return nil
			} else if err != nil {
				return err
			}
			// 无索引的业务会话以真实文件名为准，避免大小写别名删除其他会话。
			dir, err := os.Open(m.sessionDir)
			if err != nil {
				return err
			}
			defer dir.Close()
			name := filepath.Base(path)
			for {
				names, err := dir.Readdirnames(128)
				if slices.Contains(names, name) {
					break
				}
				if errors.Is(err, io.EOF) {
					return nil
				}
				if err != nil {
					return err
				}
			}
		}
		m.mu.Lock()
		if m.active[id] != nil {
			m.mu.Unlock()
			return errors.New("会话正在回复，请结束后再操作")
		}
		if file := m.shards[id]; file != nil {
			delete(m.shards, id)
			m.idle = nil
			err = file.db.Close()
		}
		m.mu.Unlock()
		if err != nil {
			return err
		}
		if deleteIndex && sessions != nil {
			if err := sessions.Delete([]byte(id)); err != nil {
				return err
			}
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	})
}
