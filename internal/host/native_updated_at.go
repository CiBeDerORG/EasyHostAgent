package host

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// nativeUpdatedAt 每次读取持久化的成功部署记录，而非进程启动时间。
// 安装脚本在服务成功启动后原子写入，普通重启和失败回滚不改变该记录。
func (s *Service) nativeUpdatedAt() string {
	path := filepath.Join(s.dataDir, "native-updated-at")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 128 {
		return ""
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid != uint32(os.Geteuid()) {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil || !os.SameFile(info, current) {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(f, 129))
	if err != nil || len(raw) > 128 {
		return ""
	}
	recorded, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(raw)))
	if err != nil || recorded.After(time.Now()) {
		return ""
	}
	// BSD date 仅支持秒；同次原子写入的文件时间提供更精细的完成时间。
	if modified := current.ModTime(); modified.After(recorded) && modified.Sub(recorded) < 2*time.Second && !modified.After(time.Now()) {
		recorded = modified
	}
	return recorded.UTC().Format(time.RFC3339Nano)
}
