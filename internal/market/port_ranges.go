package market

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const maxMappedPorts = 100

var portRangeToken = regexp.MustCompile(`^[1-9][0-9]{0,4}(-[1-9][0-9]{0,4})?$`)

// parsePortRanges 只接受单端口或闭区间，空值表示不增加映射。
func parsePortRanges(value string) (map[int]bool, error) {
	ports := map[int]bool{}
	if value == "" {
		return ports, nil
	}
	if len(value) > 1200 {
		return nil, errors.New("端口范围配置过长")
	}
	for _, token := range strings.Split(value, ",") {
		if !portRangeToken.MatchString(token) {
			return nil, errors.New("端口范围格式无效")
		}
		first, last, ranged := strings.Cut(token, "-")
		start, _ := strconv.Atoi(first)
		end := start
		if ranged {
			end, _ = strconv.Atoi(last)
		}
		if start > end || end > 65535 || end-start+1+len(ports) > maxMappedPorts {
			return nil, errors.New("端口范围倒置、越界或数量超过 100")
		}
		for p := start; p <= end; p++ {
			if ports[p] {
				return nil, errors.New("端口范围重复")
			}
			ports[p] = true
		}
	}
	return ports, nil
}

// validatePortRangeValues 在写入配置前拒绝与清单固定 TCP 端口及其他范围冲突的值。
func (m manifest) validatePortRangeValues(values map[string]string) error {
	reserved := map[int]bool{}
	for _, p := range m.Ports {
		if p.Protocol != "tcp" && p.Protocol != "" {
			continue
		}
		reserved[p.ContainerPort] = true
		if host, err := strconv.Atoi(values[p.HostPortKey]); err == nil {
			reserved[host] = true
		}
	}
	for _, f := range m.Config {
		if f.Type != "port_ranges" {
			continue
		}
		ports, err := parsePortRanges(values[f.Key])
		if err != nil {
			return err
		}
		for port := range ports {
			if reserved[port] {
				return fmt.Errorf("配置字段 %s 的端口 %d 与应用端口冲突", f.Key, port)
			}
			reserved[port] = true
		}
	}
	return nil
}

// 固定的公共覆盖文件是唯一额外允许的路径；禁止任意第三个 Compose 文件。
// 覆盖文件及其目录须存在且不能被其他用户修改或通过符号链接替换。
func validDeployComposeFiles(actual, base, override string) bool {
	if actual == base {
		return true
	}
	if actual != base+","+override {
		return false
	}
	dir, err := os.Lstat(filepath.Dir(override))
	if err != nil || !dir.IsDir() || dir.Mode().Perm()&0022 != 0 {
		return false
	}
	file, err := os.Lstat(override)
	return err == nil && file.Mode().IsRegular() && file.Mode().Perm()&0022 == 0
}
