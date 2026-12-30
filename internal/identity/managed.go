package identity

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

// 托管虚拟 Key：由看板或 CLI 创建、撤销的 Key，落盘在 server.key_file。
//
// 为什么和配置文件分开：配置文件里的 server.api_keys 只引用环境变量，
// 改一把 Key 要改 systemd 环境并重启；托管 Key 要能在看板上即时创建/撤销，
// 所以单独存一个文件，加载时与配置里的 Key 按名称合并。
//
// 文件里保存的是明文密钥（权限 0600）。DESIGN.md 已确认「Key 的价值是归因与
// 限流，不是认证强度」，存哈希换不来实际安全收益，反而让看板无法再次展示。
// 能读到这个文件的攻击者同样能读到进程环境里的 Key。

const (
	managedKeyPrefix = "sk-gw-"
	managedFileVer   = 1
)

// ErrManagedKeyNotFound 表示托管 Key 不存在。
var ErrManagedKeyNotFound = errors.New("托管 Key 不存在")

// ManagedKey 是一把托管虚拟 Key。
type ManagedKey struct {
	Name      string    `json:"name"`
	Secret    string    `json:"secret"`
	Note      string    `json:"note,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt string    `json:"expires_at,omitempty"`
	// Pin 可选：该 Key 的请求固定到 provider/model（与 server.api_keys[].pin 同义）。
	Pin string `json:"pin,omitempty"`
}

type managedEntry struct {
	key     ManagedKey
	expires time.Time // 零值表示永不过期
}

type managedFile struct {
	Version int          `json:"version"`
	Keys    []ManagedKey `json:"keys"`
}

// ManagedStore 是托管虚拟 Key 的文件存储。并发安全。
type ManagedStore struct {
	mu   sync.RWMutex
	path string
	keys map[string]managedEntry // name -> entry
	now  func() time.Time
}

// OpenManagedStore 打开（必要时稍后创建）托管 Key 文件。
//
// 文件不存在视为空库，不报错——还没在看板上创建过 Key 是正常状态。
func OpenManagedStore(path string) (*ManagedStore, error) {
	if path == "" {
		return nil, errors.New("托管 Key 文件路径为空")
	}
	m := &ManagedStore{path: path, keys: make(map[string]managedEntry), now: time.Now}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return m, nil
		}
		return nil, fmt.Errorf("读取托管 Key 文件: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return m, nil
	}
	var f managedFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("解析托管 Key 文件 %s: %w", path, err)
	}
	secrets := make(map[string]string, len(f.Keys))
	for _, k := range f.Keys {
		if strings.TrimSpace(k.Name) == "" || k.Secret == "" {
			return nil, fmt.Errorf("托管 Key 文件 %s 中存在缺少 name 或 secret 的条目", path)
		}
		if _, dup := m.keys[k.Name]; dup {
			return nil, fmt.Errorf("托管 Key 文件 %s 中名称 %q 重复", path, k.Name)
		}
		if prev, dup := secrets[k.Secret]; dup {
			return nil, fmt.Errorf("托管 Key 文件 %s 中 %q 与 %q 使用了相同的密钥", path, k.Name, prev)
		}
		secrets[k.Secret] = k.Name
		var expires time.Time
		if strings.TrimSpace(k.ExpiresAt) != "" {
			t, ok := config.ParseKeyExpiry(k.ExpiresAt)
			if !ok {
				return nil, fmt.Errorf("托管 Key %q 的 expires_at %q 无法解析", k.Name, k.ExpiresAt)
			}
			expires = t
		}
		m.keys[k.Name] = managedEntry{key: k, expires: expires}
	}
	return m, nil
}

// Path 返回文件路径。
func (m *ManagedStore) Path() string { return m.path }

// validKeyName 校验 Key 名称：1..64 个字符，可见字符，不含空白与控制字符。
// 名称会进入用量记录的 client 字段并展示在看板上，所以不接受空白和控制字符。
func validKeyName(name string) error {
	if name == "" {
		return errors.New("Key 名称不能为空")
	}
	if utf8.RuneCountInString(name) > 64 {
		return errors.New("Key 名称不能超过 64 个字符")
	}
	for _, r := range name {
		if r == utf8.RuneError || unicode.IsSpace(r) || unicode.IsControl(r) {
			return errors.New("Key 名称不能包含空白或控制字符")
		}
	}
	return nil
}

// Create 创建一把新的托管 Key。名称或密钥冲突时返回错误，不覆盖已有 Key。
func (m *ManagedStore) Create(name, note, expiresAt string) (ManagedKey, error) {
	name = strings.TrimSpace(name)
	if err := validKeyName(name); err != nil {
		return ManagedKey{}, err
	}
	note = strings.TrimSpace(note)
	if utf8.RuneCountInString(note) > 128 {
		return ManagedKey{}, errors.New("备注不能超过 128 个字符")
	}
	expiresAt = strings.TrimSpace(expiresAt)
	var expires time.Time
	if expiresAt != "" {
		t, ok := config.ParseKeyExpiry(expiresAt)
		if !ok {
			return ManagedKey{}, fmt.Errorf("expires_at 必须是 RFC3339 或 2006-01-02 格式，当前为 %q", expiresAt)
		}
		if !t.After(m.now()) {
			return ManagedKey{}, errors.New("到期时间必须晚于当前时间")
		}
		expires = t
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if _, dup := m.keys[name]; dup {
		return ManagedKey{}, fmt.Errorf("Key %q 已存在", name)
	}

	secret, err := generateSecret()
	if err != nil {
		return ManagedKey{}, err
	}
	for m.secretTakenLocked(secret) {
		if secret, err = generateSecret(); err != nil {
			return ManagedKey{}, err
		}
	}
	key := ManagedKey{
		Name:      name,
		Secret:    secret,
		Note:      note,
		CreatedAt: m.now(),
		ExpiresAt: expiresAt,
	}
	next := m.cloneLocked()
	next[name] = managedEntry{key: key, expires: expires}
	if err := m.persistLocked(next); err != nil {
		return ManagedKey{}, err
	}
	m.keys = next
	return key, nil
}

// Revoke 撤销一把托管 Key。撤销即时生效，不可恢复。
func (m *ManagedStore) Revoke(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.keys[name]; !ok {
		return ErrManagedKeyNotFound
	}
	next := m.cloneLocked()
	delete(next, name)
	if err := m.persistLocked(next); err != nil {
		return err
	}
	m.keys = next
	return nil
}

// SetPin 设置或清除（pin=""）托管 Key 的固定模型。立即生效，不需要热加载。
func (m *ManagedStore) SetPin(name, pin string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.keys[name]
	if !ok {
		return ErrManagedKeyNotFound
	}
	if e.key.Pin == pin {
		return nil
	}
	next := m.cloneLocked()
	e.key.Pin = pin
	next[name] = e
	if err := m.persistLocked(next); err != nil {
		return err
	}
	m.keys = next
	return nil
}

// PinFor 返回托管 Key 的固定模型；Key 不存在或无固定模型时返回空串。
func (m *ManagedStore) PinFor(name string) string {
	if m == nil || name == "" {
		return ""
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.keys[name].key.Pin
}

// Lookup 按密钥查找托管 Key。已过期的 Key 不会被命中。
func (m *ManagedStore) Lookup(secret string) (Client, bool) {
	if m == nil || secret == "" {
		return Client{}, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	now := m.now()
	var found Client
	ok := false
	// 遍历全部条目做常量时间比较，耗时与命中位置无关。
	for _, e := range m.keys {
		if subtle.ConstantTimeCompare([]byte(e.key.Secret), []byte(secret)) == 1 {
			if !e.expires.IsZero() && !now.Before(e.expires) {
				continue
			}
			found, ok = Client{Name: e.key.Name}, true
		}
	}
	return found, ok
}

// ActiveCount 返回未过期托管 Key 的数量。
func (m *ManagedStore) ActiveCount() int {
	if m == nil {
		return 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	now := m.now()
	n := 0
	for _, e := range m.keys {
		if e.expires.IsZero() || now.Before(e.expires) {
			n++
		}
	}
	return n
}

// List 返回全部托管 Key，按创建时间、名称排序。
func (m *ManagedStore) List() []ManagedKey {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ManagedKey, 0, len(m.keys))
	for _, e := range m.keys {
		out = append(out, e.key)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// Expired 判断某个到期时间是否已过期（空串表示永不过期）。
func Expired(expiresAt string, now time.Time) bool {
	if strings.TrimSpace(expiresAt) == "" {
		return false
	}
	t, ok := config.ParseKeyExpiry(expiresAt)
	if !ok {
		return true
	}
	return !now.Before(t)
}

func (m *ManagedStore) secretTakenLocked(secret string) bool {
	for _, e := range m.keys {
		if e.key.Secret == secret {
			return true
		}
	}
	return false
}

func (m *ManagedStore) cloneLocked() map[string]managedEntry {
	next := make(map[string]managedEntry, len(m.keys)+1)
	for k, v := range m.keys {
		next[k] = v
	}
	return next
}

// persistLocked 原子写入文件：先写同目录临时文件再 rename，避免写一半断电留下坏文件。
func (m *ManagedStore) persistLocked(keys map[string]managedEntry) error {
	f := managedFile{Version: managedFileVer, Keys: make([]ManagedKey, 0, len(keys))}
	for _, e := range keys {
		f.Keys = append(f.Keys, e.key)
	}
	sort.Slice(f.Keys, func(i, j int) bool {
		if !f.Keys[i].CreatedAt.Equal(f.Keys[j].CreatedAt) {
			return f.Keys[i].CreatedAt.Before(f.Keys[j].CreatedAt)
		}
		return f.Keys[i].Name < f.Keys[j].Name
	})
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化托管 Key: %w", err)
	}
	dir := filepath.Dir(m.path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("创建托管 Key 目录: %w", err)
		}
	}
	tmp, err := os.CreateTemp(dir, ".virtual-keys-*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时文件: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("设置托管 Key 文件权限: %w", err)
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("写入托管 Key 文件: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("同步托管 Key 文件: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("关闭临时文件: %w", err)
	}
	if err := os.Rename(tmpName, m.path); err != nil {
		cleanup()
		return fmt.Errorf("替换托管 Key 文件: %w", err)
	}
	return nil
}

func generateSecret() (string, error) {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("生成 Key 密钥: %w", err)
	}
	return managedKeyPrefix + hex.EncodeToString(b[:]), nil
}

// KeyInfo 是管理面与看板展示用的 Key 视图（配置里的 Key + 托管 Key 合并）。
type KeyInfo struct {
	Name      string    `json:"name"`
	Source    string    `json:"source"` // config | managed
	Env       string    `json:"env,omitempty"`
	Pin       string    `json:"pin,omitempty"`
	Note      string    `json:"note,omitempty"`
	Secret    string    `json:"secret,omitempty"` // 仅托管 Key 展示（文件本身也是明文）
	CreatedAt time.Time `json:"created_at,omitempty"`
	ExpiresAt string    `json:"expires_at,omitempty"`
	Expired   bool      `json:"expired,omitempty"`
}

// ListKeyInfos 合并配置里的虚拟 Key 与托管 Key，供管理 API 与看板展示。
func ListKeyInfos(cfg *config.Config, m *ManagedStore) []KeyInfo {
	out := make([]KeyInfo, 0)
	now := m.nowOr(time.Now)
	if cfg != nil {
		for _, k := range cfg.Server.APIKeys {
			out = append(out, KeyInfo{
				Name:      k.Name,
				Source:    "config",
				Env:       k.Env,
				Pin:       k.Pin,
				ExpiresAt: k.ExpiresAt,
				Expired:   Expired(k.ExpiresAt, now),
			})
		}
	}
	for _, k := range m.List() {
		out = append(out, KeyInfo{
			Name:      k.Name,
			Source:    "managed",
			Note:      k.Note,
			Pin:       k.Pin,
			Secret:    k.Secret,
			CreatedAt: k.CreatedAt,
			ExpiresAt: k.ExpiresAt,
			Expired:   Expired(k.ExpiresAt, now),
		})
	}
	return out
}

func (m *ManagedStore) nowOr(fallback func() time.Time) time.Time {
	if m != nil && m.now != nil {
		return m.now()
	}
	return fallback()
}
