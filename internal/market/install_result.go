package market

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/CiBeDerORG/EasyHostAgent/internal/bundles"
)

const installResultScript = "deploy/get-install-result.sh"
const maxInstallResult = 16 << 10

var ErrInstallResultUnavailable = errors.New("应用初始化信息不可用，请确认应用已安装且服务已就绪")
var ErrInstallResultUnsupported = errors.New("当前安装包未提供初始化信息查询")

// InstallResult 仅用于已授权的即时查询，禁止加入 Record、操作日志或持久化任务结果。
type InstallResult struct {
	Auth struct {
		Provider   string `json:"provider"`
		State      string `json:"state"`
		SetupToken string `json:"setup_token,omitempty"`
	} `json:"auth"`
	AccessURL string `json:"access_url"`
	SetupURL  string `json:"setup_url,omitempty"`
}

func resultURL(value string) (*url.URL, bool) {
	u, err := url.Parse(value)
	return u, err == nil && u != nil && (u.Scheme == "http" || u.Scheme == "https") &&
		u.Hostname() != "" && u.User == nil && u.Opaque == "" && u.RawQuery == "" &&
		!u.ForceQuery && u.Fragment == "" && !strings.ContainsAny(value, "\\\r\n\t")
}

func decodeInstallResult(raw []byte) (InstallResult, error) {
	var result InstallResult
	if len(raw) == 0 || len(raw) > maxInstallResult {
		return result, ErrInstallResultUnavailable
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&result) != nil || d.Decode(new(any)) != io.EOF {
		return InstallResult{}, ErrInstallResultUnavailable
	}
	if !appID.MatchString(result.Auth.Provider) || len(result.Auth.Provider) > 64 {
		return InstallResult{}, ErrInstallResultUnavailable
	}
	access, ok := resultURL(result.AccessURL)
	if !ok {
		return InstallResult{}, ErrInstallResultUnavailable
	}
	switch result.Auth.State {
	case "pending_setup":
		setup, ok := resultURL(result.SetupURL)
		if !ok || setup.Scheme != access.Scheme || setup.Host != access.Host ||
			result.Auth.SetupToken == "" || strings.ContainsAny(result.Auth.SetupToken, "\x00\r\n") {
			return InstallResult{}, ErrInstallResultUnavailable
		}
	case "initialized":
		if result.Auth.SetupToken != "" || result.SetupURL != "" {
			return InstallResult{}, ErrInstallResultUnavailable
		}
	default:
		return InstallResult{}, ErrInstallResultUnavailable
	}
	return result, nil
}

// 不嵌入 bytes.Buffer，避免 io.Copy 通过 ReadFrom 绕开长度限制。
type resultOutput struct{ buf bytes.Buffer }

func (b *resultOutput) Len() int      { return b.buf.Len() }
func (b *resultOutput) Bytes() []byte { return b.buf.Bytes() }
func (b *resultOutput) Write(p []byte) (int, error) {
	if len(p) > maxInstallResult-b.Len() {
		return 0, ErrInstallResultUnavailable
	}
	return b.buf.Write(p)
}

// 固定文件名为通用可选能力。只认可当前受管安装记录绑定的候选包，
// 不接受控制端提供脚本路径、内容、参数或其他应用的包摘要。
func resultScriptDeclared(info bundles.CandidateInfo, files map[string][]byte) bool {
	path := info.ApplicationID + "/" + installResultScript
	for _, f := range info.Files {
		if f.Source == path && f.Destination == path && f.Mode == "0755" && len(files[path]) > 0 {
			return true
		}
	}
	return false
}

func (s *Service) verifyResultFiles(info bundles.CandidateInfo, files map[string][]byte) error {
	root := filepath.Dir(s.root)
	if err := ensureSoftwareRoot(root, s.platform); err != nil {
		return ErrInstallResultUnavailable
	}
	prefix := info.ApplicationID + "/deploy/"
	// 校验应用自己的辅助文件，避免只验证入口、却执行被替换的 common.sh。
	for _, f := range info.Files {
		if !strings.HasPrefix(f.Destination, prefix) {
			continue
		}
		target := filepath.Join(root, f.Destination)
		for dir := filepath.Dir(target); dir != root; dir = filepath.Dir(dir) {
			st, err := os.Lstat(dir)
			if err != nil || !st.IsDir() || trustedManagedDir(dir, root, s.platform) != nil {
				return ErrInstallResultUnavailable
			}
		}
		st, err := os.Lstat(target)
		if err != nil || !st.Mode().IsRegular() || !trustedDirectoryMode(target, root, s.platform, st) {
			return ErrInstallResultUnavailable
		}
		owner, ok := st.Sys().(*syscall.Stat_t)
		if !ok || !trustedPathOwner(target, root, s.platform, owner.Uid) || st.Size() != int64(len(files[f.Destination])) {
			return ErrInstallResultUnavailable
		}
		raw, err := os.ReadFile(target)
		if err != nil || !bytes.Equal(raw, files[f.Destination]) {
			return ErrInstallResultUnavailable
		}
	}
	return nil
}

// QueryInstallResult 重新读取当前初始化信息，不在 Agent 中保存令牌。
// 生命周期操作与查询使用同一把锁，防止更新/卸载期间读取到旧安装的凭据。
func (s *Service) QueryInstallResult(ctx context.Context, controller string, ref Ref, authorized func() bool) (InstallResult, error) {
	if !s.hasGrant(controller, ref) || !authorized() {
		return InstallResult{}, ErrDenied
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !authorized() {
		return InstallResult{}, ErrDenied
	}
	if s.active != "" {
		return InstallResult{}, ErrBusy
	}
	if s.ctx.Err() != nil {
		return InstallResult{}, ErrInstallResultUnavailable
	}
	rec, err := s.read(ref.App)
	if err != nil || rec.Ref != ref || !rec.Managed || rec.Result != "succeeded" ||
		rec.Mode != directDeployMode || !bundles.ValidDigest(rec.Digest) || s.cache == nil {
		return InstallResult{}, ErrInstallResultUnavailable
	}
	info, files, err := s.cache.ReadCandidate(rec.Digest)
	if err != nil || info.SourceID != ref.Source || info.ApplicationID != ref.App {
		return InstallResult{}, ErrInstallResultUnavailable
	}
	m, err := loadManifest(info, files)
	if err != nil || m.Version != 2 || !deployLayout(m) {
		return InstallResult{}, ErrInstallResultUnavailable
	}
	if !resultScriptDeclared(info, files) {
		return InstallResult{}, ErrInstallResultUnsupported
	}
	if err := s.verifyResultFiles(info, files); err != nil {
		return InstallResult{}, err
	}
	// 同名容器不能作为安装归属证明。
	queryCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	snap, err := s.scan(queryCtx)
	if err != nil || !snap.Complete {
		return InstallResult{}, ErrInstallResultUnavailable
	}
	found := false
	for _, p := range snap.Resources {
		if p.ComposeProject != ref.App {
			continue
		}
		if found || p.Status != "running" || !s.validLegacyProject(p, ref.App) {
			return InstallResult{}, ErrInstallResultUnavailable
		}
		found = true
	}
	if !found {
		return InstallResult{}, ErrInstallResultUnavailable
	}
	if !authorized() {
		return InstallResult{}, ErrDenied
	}
	work := s.legacyWorkdir(ref.App)
	cmd := exec.CommandContext(queryCtx, "/bin/bash", filepath.Join(work, "get-install-result.sh"))
	cmd.Dir, cmd.Env = work, scriptEnvironment(s.platform)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	var output resultOutput
	cmd.Stdout, cmd.Stderr = &output, io.Discard
	// 不使用 CombinedOutput、scriptFailureMessage 或日志输出，错误永远不包含子进程输出。
	if err := cmd.Run(); err != nil {
		return InstallResult{}, ErrInstallResultUnavailable
	}
	if !authorized() {
		return InstallResult{}, ErrDenied
	}
	return decodeInstallResult(output.Bytes())
}
