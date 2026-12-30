// Package console 提供管理端 Web 页面：单管理员账号（用户名 + 密码）登录，
// 管理虚拟 Key、模型、固定模型、额度、配置与决策日志等。
//
// 与看板（internal/webui）的分工：看板只读、展示用量；管理端能写入，单独监听、
// 单独登录。管理端的所有管理操作都经本机管理 API（internal/admin）完成：
// 浏览器只拿到会话 cookie，管理令牌只在服务端注入，不下发前端。
package console

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	defaultUsername = "admin"
	minPasswordLen  = 8
)

// Credentials 是管理员账号凭据。密码只存 bcrypt 哈希，不存明文。
type Credentials struct {
	Username     string    `json:"username"`
	PasswordHash string    `json:"password_hash"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// CredentialStore 是管理员凭据的落盘存储。并发安全。
type CredentialStore struct {
	mu   sync.RWMutex
	path string
	cred Credentials
}

// OpenCredentialStore 打开管理员凭据文件；不存在时创建默认账号 admin
// 并生成随机初始密码，返回的 initialPassword 只在这一次非空，供调用方打印。
func OpenCredentialStore(path string) (store *CredentialStore, initialPassword string, err error) {
	if strings.TrimSpace(path) == "" {
		return nil, "", errors.New("管理员凭据文件路径为空")
	}
	s := &CredentialStore{path: path}
	data, rerr := os.ReadFile(path)
	if rerr != nil {
		if !errors.Is(rerr, os.ErrNotExist) {
			return nil, "", fmt.Errorf("读取管理员凭据: %w", rerr)
		}
		pwd, gerr := generatePassword()
		if gerr != nil {
			return nil, "", gerr
		}
		hash, herr := bcrypt.GenerateFromPassword([]byte(pwd), bcrypt.DefaultCost)
		if herr != nil {
			return nil, "", fmt.Errorf("生成密码哈希: %w", herr)
		}
		s.cred = Credentials{
			Username:     defaultUsername,
			PasswordHash: string(hash),
			UpdatedAt:    time.Now(),
		}
		if perr := s.persist(s.cred); perr != nil {
			return nil, "", perr
		}
		return s, pwd, nil
	}
	var cred Credentials
	if err := json.Unmarshal(data, &cred); err != nil {
		return nil, "", fmt.Errorf("解析管理员凭据 %s: %w", path, err)
	}
	if strings.TrimSpace(cred.Username) == "" || cred.PasswordHash == "" {
		return nil, "", fmt.Errorf("管理员凭据 %s 缺少 username 或 password_hash", path)
	}
	if _, err := bcrypt.Cost([]byte(cred.PasswordHash)); err != nil {
		return nil, "", fmt.Errorf("管理员凭据 %s 的密码哈希无效: %w", path, err)
	}
	s.cred = cred
	return s, "", nil
}

// Username 返回当前管理员用户名。
func (s *CredentialStore) Username() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cred.Username
}

// Verify 校验用户名与密码。用户名不匹配时也照常跑一遍 bcrypt，避免用耗时枚举用户名。
func (s *CredentialStore) Verify(username, password string) bool {
	s.mu.RLock()
	cred := s.cred
	s.mu.RUnlock()
	pwOK := bcrypt.CompareHashAndPassword([]byte(cred.PasswordHash), []byte(password)) == nil
	userOK := subtle.ConstantTimeCompare([]byte(strings.TrimSpace(username)), []byte(cred.Username)) == 1
	return pwOK && userOK
}

// ChangePassword 校验旧密码后修改密码。新密码至少 8 位，且不超过 bcrypt 的 72 字节上限。
func (s *CredentialStore) ChangePassword(username, oldPassword, newPassword string) error {
	if !s.Verify(username, oldPassword) {
		return errors.New("原密码不正确")
	}
	if len(newPassword) < minPasswordLen {
		return fmt.Errorf("新密码至少 %d 位", minPasswordLen)
	}
	if len(newPassword) > 72 {
		return errors.New("新密码过长（最多 72 字节）")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("生成密码哈希: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := Credentials{
		Username:     s.cred.Username,
		PasswordHash: string(hash),
		UpdatedAt:    time.Now(),
	}
	if err := s.persist(next); err != nil {
		return err
	}
	s.cred = next
	return nil
}

// persist 原子写入凭据文件（0600）。
func (s *CredentialStore) persist(cred Credentials) error {
	data, err := json.MarshalIndent(cred, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化管理员凭据: %w", err)
	}
	dir := filepath.Dir(s.path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("创建管理员凭据目录: %w", err)
		}
	}
	tmp, err := os.CreateTemp(dir, ".admin-console-*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时文件: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("设置管理员凭据权限: %w", err)
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("写入管理员凭据: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("同步管理员凭据: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("关闭临时文件: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		cleanup()
		return fmt.Errorf("替换管理员凭据: %w", err)
	}
	return nil
}

func generatePassword() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("生成初始密码: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}
