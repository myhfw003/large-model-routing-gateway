package admin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// overrides 变更历史：每次成功写入覆盖文件后，把当期内容快照到
// <overrides 所在目录>/config-history/，支持列表查看与一键回滚。
// 只保留最近 historyKeep 份。
const historyKeep = 100

func (s *Server) historyDir() string {
	return filepath.Join(filepath.Dir(s.deps.OverridesPath), "config-history")
}

// snapshotOverrides 把一份覆盖文件内容存入历史目录；与最新一份相同则跳过。
// 调用方需持有 s.mu。
func (s *Server) snapshotOverrides(content []byte) error {
	if len(bytes.TrimSpace(content)) == 0 {
		return nil
	}
	dir := s.historyDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	existing, _ := listHistoryFiles(dir)
	if len(existing) > 0 {
		if latest, err := os.ReadFile(filepath.Join(dir, existing[0].ID)); err == nil && bytes.Equal(latest, content) {
			return nil
		}
	}
	stamp := time.Now().UTC().Format("20060102T150405.000000")
	tmp, err := os.CreateTemp(dir, "overrides-"+stamp+"-*.yaml")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	_ = os.Chmod(tmpName, 0o600)

	all, err := listHistoryFiles(dir)
	if err == nil && len(all) > historyKeep {
		for _, old := range all[historyKeep:] {
			_ = os.Remove(filepath.Join(dir, old.ID))
		}
	}
	return nil
}

type historyEntry struct {
	ID   string `json:"id"`
	Time string `json:"time"`
	Size int64  `json:"size"`
}

// listHistoryFiles 返回历史目录里的快照，按文件名倒序（最新在前）。
func listHistoryFiles(dir string) ([]historyEntry, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]historyEntry, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, "overrides-") || !strings.HasSuffix(name, ".yaml") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, historyEntry{
			ID:   name,
			Time: info.ModTime().Format(time.RFC3339),
			Size: info.Size(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out, nil
}

// validHistoryID 防止路径穿越：只接受历史目录里的普通文件名。
func validHistoryID(id string) bool {
	if id == "" || filepath.Base(id) != id || strings.ContainsAny(id, `/\`) {
		return false
	}
	return strings.HasPrefix(id, "overrides-") && strings.HasSuffix(id, ".yaml")
}

func (s *Server) readHistorySnapshot(id string) ([]byte, error) {
	if !validHistoryID(id) {
		return nil, fmt.Errorf("无效的历史快照 ID %q", id)
	}
	return os.ReadFile(filepath.Join(s.historyDir(), id))
}

// writeOverridesRaw 原子写入覆盖文件原始内容（临时文件 + rename）。
func writeOverridesRaw(path string, data []byte) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(dir, ".overrides-*.yaml")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// handleConfigHistory 列出覆盖文件的变更历史（最新在前）。
func (s *Server) handleConfigHistory(w http.ResponseWriter, r *http.Request) {
	items, err := listHistoryFiles(s.historyDir())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "读取配置历史失败: "+err.Error())
		return
	}
	if items == nil {
		items = []historyEntry{}
	}
	writeAdminJSON(w, http.StatusOK, map[string]any{"history": items})
}

// handleConfigHistoryGet 返回某个历史快照的原始 YAML 内容。
func (s *Server) handleConfigHistoryGet(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	data, err := s.readHistorySnapshot(id)
	if err != nil {
		if os.IsNotExist(err) {
			writeAdminError(w, http.StatusNotFound, "历史快照不存在: "+id)
			return
		}
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeAdminJSON(w, http.StatusOK, map[string]any{"id": id, "content": string(data)})
}

// handleConfigRestore 把某个历史快照恢复为当前 overrides 并热加载；
// 热加载失败自动回滚到恢复前的内容。
func (s *Server) handleConfigRestore(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.ID) == "" {
		writeAdminError(w, http.StatusBadRequest, "请求体需要 {\"id\": \"...\"}")
		return
	}
	content, err := s.readHistorySnapshot(body.ID)
	if err != nil {
		if os.IsNotExist(err) {
			writeAdminError(w, http.StatusNotFound, "历史快照不存在: "+body.ID)
			return
		}
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	old, oldErr := os.ReadFile(s.deps.OverridesPath)
	existed := oldErr == nil
	if oldErr != nil && !os.IsNotExist(oldErr) {
		writeAdminError(w, http.StatusInternalServerError, oldErr.Error())
		return
	}
	if err := writeOverridesRaw(s.deps.OverridesPath, content); err != nil {
		writeAdminError(w, http.StatusInternalServerError, "写入覆盖文件失败: "+err.Error())
		return
	}
	if s.deps.Reload != nil {
		if err := s.deps.Reload(); err != nil {
			if existed {
				_ = writeOverridesRaw(s.deps.OverridesPath, old)
			} else {
				_ = os.Remove(s.deps.OverridesPath)
			}
			writeAdminError(w, http.StatusBadRequest, "恢复后配置校验失败，已回滚: "+err.Error())
			return
		}
	}
	_ = s.snapshotOverrides(content)
	writeAdminJSON(w, http.StatusOK, map[string]any{"restored": body.ID})
}
