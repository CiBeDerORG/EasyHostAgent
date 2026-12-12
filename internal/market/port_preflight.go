package market

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/CiBeDerORG/EasyHostAgent/internal/dockerengine"
)

// 固定包中的能力声明提供绑定地址字段。不得使用请求提交的任意地址或执行声明。
func portPreflightValidator(m manifest, files map[string][]byte, snap dockerengine.GroupedInventory) func(map[string]string) error {
	return func(values map[string]string) error {
		return preflightPublishedPorts(m, files[m.ID+"/deploy/docker-port-mapping.env"], snap, values)
	}
}

func preflightPublishedPorts(m manifest, definition []byte, snap dockerengine.GroupedInventory, values map[string]string) error {
	ports := map[int]bool{}
	var rangeKey string
	for _, f := range m.Config {
		if f.Type != "port_ranges" || values[f.Key] == "" {
			continue
		}
		if rangeKey != "" {
			return errors.New("当前只支持一个 Docker 端口范围能力字段")
		}
		rangeKey = f.Key
		var err error
		ports, err = parsePortRanges(values[f.Key])
		if err != nil {
			return err
		}
	}
	if len(ports) == 0 {
		return nil
	}
	if err := validateOtherDockerPorts(m.ID, snap, ports); err != nil {
		return err
	}
	// 历史测试或无能力声明的包不能推断绑定 IP；真实 v2 源必须包含声明。
	if len(definition) == 0 || len(definition) > 8192 {
		return errors.New("缺少有效的 Docker 端口映射能力声明")
	}
	declared := map[string]string{}
	for _, line := range strings.Split(string(definition), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if _, dup := declared[key]; !ok || dup {
			return errors.New("Docker 端口映射能力声明无效")
		}
		declared[key] = value
	}
	if declared["PORT_MAPPING_CONFIG_KEY"] != rangeKey {
		return errors.New("端口范围字段与能力声明不一致")
	}
	bindKey := declared["PORT_MAPPING_BIND_ADDRESS_KEY"]
	bindIP := values[bindKey]
	valid := false
	for _, f := range m.Config {
		if f.Key == bindKey && f.Type == "ipv4" && f.Target == "env" && f.validate(bindIP) == nil && net.ParseIP(bindIP).To4() != nil {
			valid = true
			break
		}
	}
	if !valid {
		return errors.New("端口映射绑定 IPv4 地址无效")
	}
	// 仅排除本应用已实际发布、绑定地址相同的端口，避免将自己的监听误判为冲突。
	for _, p := range snap.Resources {
		if p.ComposeProject != m.ID {
			continue
		}
		for _, c := range p.Containers {
			if c.State != "running" {
				continue
			}
			for _, port := range c.Ports {
				if port.Type == "tcp" && port.IP == bindIP {
					delete(ports, int(port.PublicPort))
				}
			}
		}
	}
	for port := range ports {
		listener, err := net.Listen("tcp4", net.JoinHostPort(bindIP, strconv.Itoa(port)))
		if err != nil {
			return fmt.Errorf("宿主 TCP 端口 %s:%d 无法绑定（已占用、地址不可用或权限不足）：%w", bindIP, port, err)
		}
		if err := listener.Close(); err != nil {
			return fmt.Errorf("宿主端口 %d 预检释放失败：%w", port, err)
		}
	}
	return nil
}
