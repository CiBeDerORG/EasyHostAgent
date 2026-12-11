package market

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/CiBeDerORG/EasyHostAgent/internal/bundles"
	"github.com/CiBeDerORG/EasyHostAgent/internal/dockerengine"
)

const reconfigurePortsScript = "deploy/reconfigure-ports.sh"

type PortConfigRequest struct {
	Ref
	Revision string            `json:"revision"`
	Config   map[string]string `json:"config"`
}

type PortConfigField struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Type        string `json:"type"`
	Description string `json:"description"`
	Required    bool   `json:"required"`
	Default     string `json:"default"`
}

type PortConfig struct {
	Revision string            `json:"revision"`
	Config   []PortConfigField `json:"config"`
}

type portConfigState struct {
	record         Record
	manifest       manifest
	path           string
	raw            []byte
	env            *configFile
	values         map[string]string
	response       PortConfig
	snapshot       dockerengine.GroupedInventory
	portDefinition []byte
}

func portConfigDeclared(m manifest, info bundles.CandidateInfo, files map[string][]byte) bool {
	if m.Version != 2 {
		return false
	}
	hasEditableRange := false
	for _, f := range m.Config {
		if editablePortRange(f) {
			hasEditableRange = true
			break
		}
	}
	if !hasEditableRange {
		return false
	}
	path := info.ApplicationID + "/" + reconfigurePortsScript
	for _, f := range info.Files {
		if f.Source == path && f.Destination == path && f.Mode == "0755" && len(files[path]) > 0 {
			return true
		}
	}
	return false
}

func editablePortRange(f field) bool {
	return f.Type == "port_ranges" && f.Target == "env" && (f.CustomInput == nil || *f.CustomInput) && (f.Editable == nil || *f.Editable)
}

// loadPortConfig 仅在持有应用生命周期锁时调用，只使用安装记录固定的候选包。
func (s *Service) loadPortConfig(ctx context.Context, ref Ref) (portConfigState, error) {
	var state portConfigState
	if s.active != "" {
		return state, ErrBusy
	}
	if s.ctx.Err() != nil {
		return state, errors.New("Agent 正在关闭")
	}
	rec, err := s.read(ref.App)
	if err != nil || rec.Ref != ref || !rec.Managed || !rec.PortConfigAvailable ||
		(rec.Mode != directDeployMode && rec.Mode != legacyDeployMode) ||
		(rec.Result != "succeeded" && !(rec.Action == "configure_ports" && rec.Result == "failed")) || s.cache == nil {
		return state, errors.New("当前安装不支持端口编辑，请先更新应用")
	}
	info, files, err := s.cache.ReadCandidate(rec.Digest)
	if err != nil || info.SourceID != ref.Source || info.ApplicationID != ref.App {
		return state, errors.New("无法验证已安装的端口配置能力")
	}
	m, err := loadManifest(info, files)
	if err != nil || m.Version != 2 || !deployLayout(m) || !portConfigDeclared(m, info, files) {
		return state, errors.New("应用配置契约无效")
	}
	if err := s.verifyResultFiles(info, files); err != nil {
		return state, errors.New("应用部署文件与已安装包不一致，请先更新")
	}
	snap, err := s.scan(ctx)
	if err != nil || !snap.Complete {
		return state, errors.New("无法核验 Docker 项目归属")
	}
	found := false
	for _, p := range snap.Resources {
		if p.ComposeProject == ref.App {
			if found || p.Status != "running" || !s.validLegacyProject(p, ref.App) {
				return state, ErrConflict
			}
			found = true
		}
	}
	if !found {
		return state, errors.New("应用未运行，不能编辑端口")
	}
	root := filepath.Dir(s.root)
	dir := filepath.Join(root, ref.App, "config")
	st, err := os.Lstat(dir)
	if err != nil || !st.IsDir() || trustedManagedDir(dir, root, s.platform) != nil {
		return state, errors.New("应用配置目录不安全")
	}
	path := filepath.Join(dir, ".env")
	st, err = os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 1<<20 {
		return state, errors.New("应用配置文件不可用")
	}
	owner, ok := st.Sys().(*syscall.Stat_t)
	if !ok || !trustedPathOwner(path, root, s.platform, owner.Uid) {
		return state, errors.New("应用配置文件所有者不可信")
	}
	env, err := readConfig(path)
	if err != nil {
		return state, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return state, err
	}
	values := map[string]string{}
	fields := []PortConfigField{}
	for _, f := range m.Config {
		if f.Target != "env" {
			continue
		}
		v, stored := env.values[f.Key]
		if !stored && f.Default != nil {
			v = *f.Default
		}
		values[f.Key] = v
		if editablePortRange(f) {
			fields = append(fields, PortConfigField{Key: f.Key, Label: f.Label, Type: f.Type, Description: f.Description, Required: f.Required, Default: v})
		}
	}
	if len(fields) == 0 {
		return state, errors.New("应用没有可编辑端口字段")
	}
	digest := sha256.Sum256(append([]byte(rec.Digest+"\n"), raw...))
	return portConfigState{record: rec, manifest: m, path: path, raw: raw, env: env, values: values,
		response: PortConfig{Revision: hex.EncodeToString(digest[:]), Config: fields}, snapshot: snap,
		portDefinition: files[ref.App+"/deploy/docker-port-mapping.env"]}, nil
}

func (s *Service) QueryPortConfig(ctx context.Context, controller string, ref Ref, authorized func() bool) (PortConfig, error) {
	if !s.hasGrant(controller, ref) || !authorized() {
		return PortConfig{}, ErrDenied
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.loadPortConfig(ctx, ref)
	if err != nil {
		return PortConfig{}, err
	}
	if !authorized() {
		return PortConfig{}, ErrDenied
	}
	return state.response, nil
}

// 检查其他运行中容器已占用的 TCP 端口。保守地拒绝同端口，即使另一个绑定 IP 不同；Docker 最终校验宿主监听与竞争。
func validateOtherDockerPorts(app string, snapshot dockerengine.GroupedInventory, ports map[int]bool) error {
	for _, p := range snapshot.Resources {
		if p.ComposeProject == app {
			continue
		}
		for _, c := range p.Containers {
			if c.State != "running" {
				continue
			}
			for _, port := range c.Ports {
				if port.Type == "tcp" && ports[int(port.PublicPort)] {
					return fmt.Errorf("宿主端口 %d 已被其他 Docker 容器占用", port.PublicPort)
				}
			}
		}
	}
	return nil
}

func updatePortConfig(state portConfigState, input map[string]string) ([]byte, error) {
	allowed := map[string]field{}
	for _, f := range state.manifest.Config {
		if editablePortRange(f) {
			allowed[f.Key] = f
		}
	}
	if len(input) != len(allowed) || len(input) == 0 {
		return nil, errors.New("必须提交全部可编辑端口字段，不能修改其他配置")
	}
	ports := map[int]bool{}
	for key, value := range input {
		f, ok := allowed[key]
		if !ok {
			return nil, errors.New("禁止修改非端口配置")
		}
		if err := f.validate(value); err != nil {
			return nil, err
		}
		state.values[key] = value
		parsed, err := parsePortRanges(value)
		if err != nil {
			return nil, err
		}
		for p := range parsed {
			ports[p] = true
		}
	}
	if err := state.manifest.validatePortRangeValues(state.values); err != nil {
		return nil, err
	}
	if err := validateOtherDockerPorts(state.record.App, state.snapshot, ports); err != nil {
		return nil, err
	}
	if err := preflightPublishedPorts(state.manifest, state.portDefinition, state.snapshot, state.values); err != nil {
		return nil, err
	}
	lines := append([]string(nil), state.env.lines...)
	// 使用清单顺序，保留非端口字段、注释和未知旧配置。
	for _, f := range state.manifest.Config {
		value, ok := input[f.Key]
		if !ok {
			continue
		}
		line := f.Key + "=\"" + value + "\""
		if index, ok := state.env.index[f.Key]; ok {
			lines[index] = line
		} else {
			lines = append(lines, line)
		}
	}
	return []byte(strings.Join(lines, "\n") + "\n"), nil
}

func (s *Service) ConfigurePorts(ctx context.Context, controller string, req PortConfigRequest, authorized func() bool) (Record, error) {
	if !s.hasGrant(controller, req.Ref) || !authorized() {
		return Record{}, ErrDenied
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.loadPortConfig(ctx, req.Ref)
	if err != nil {
		return Record{}, err
	}
	if req.Revision != state.response.Revision {
		return Record{}, ErrConflict
	}
	next, err := updatePortConfig(state, req.Config)
	if err != nil {
		return Record{}, err
	}
	if !authorized() {
		return Record{}, ErrDenied
	}
	rec := state.record
	rec.Action, rec.Result, rec.Message, rec.OperationID = "configure_ports", "running", "", ""
	if err := s.save(rec); err != nil {
		return Record{}, err
	}
	s.active, s.activeOperation = rec.App, ""
	s.jobs.Add(1)
	go s.runPortConfig(rec, state, next, authorized)
	return rec, nil
}

func (s *Service) runPortConfigScript(ctx context.Context, app string) error {
	work := s.legacyWorkdir(app)
	cmd := exec.CommandContext(ctx, "/bin/bash", filepath.Join(work, "reconfigure-ports.sh"))
	cmd.Dir, cmd.Env = work, scriptEnvironment(s.platform)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	return cmd.Run()
}

func (s *Service) runPortConfig(rec Record, state portConfigState, next []byte, authorized func() bool) {
	defer s.jobs.Done()
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Minute)
	defer cancel()
	rec.Result, rec.Message = "failed", "端口配置未应用"
	current, err := os.ReadFile(state.path)
	if err == nil && bytes.Equal(current, state.raw) && authorized() && ctx.Err() == nil {
		if err := writeFile(state.path, next, 0600); err == nil {
			if err := s.runPortConfigScript(ctx, rec.App); err == nil {
				rec.Result, rec.Message = "succeeded", ""
			} else {
				// 只有配置仍为本次写入的值才恢复，避免覆盖主机管理员同时进行的变更。
				current, readErr := os.ReadFile(state.path)
				if readErr == nil && bytes.Equal(current, next) && writeFile(state.path, state.raw, 0600) == nil {
					rec.Message = "端口修改失败，已恢复旧配置；容器恢复尚未确认"
					rollbackCtx, stop := context.WithTimeout(s.ctx, 6*time.Minute)
					if s.runPortConfigScript(rollbackCtx, rec.App) == nil {
						rec.Message = "端口修改失败，已恢复旧配置和容器"
					}
					stop()
				} else {
					rec.Message = "端口修改失败，无法安全恢复旧配置，请核对主机"
				}
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active, s.activeOperation = "", ""
	_ = s.save(rec)
}
