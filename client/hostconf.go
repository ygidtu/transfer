package client

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// 凭证解析的优先级链（每个端点独立生效）：
//   URI内嵌 user:pass@host （最高，完全向后兼容）
// > config文件中匹配该主机的条目（ssh/config风格块）
// > TRANSFER_USERNAME / TRANSFER_PASSWORD 全局环境变量兜底
//
// config中的值支持 ${VAR} 与 ${VAR:-默认值} 展开，密码可以不落盘。

// EnvUsername / EnvPassword 全局凭证兜底环境变量的名字
const (
	EnvUsername = "TRANSFER_USERNAME"
	EnvPassword = "TRANSFER_PASSWORD"
)

// HostEntry config文件中的一个Host块（ssh/config语义的简化版）
type HostEntry struct {
	Tokens       []string // Host行的一个或多个别名/主机名token
	HostName     string   // 实际地址；URI主机不是IP字面量时用它替换，实现"别名当主机用"
	Port         string
	User         string
	Password     string
	IdentityFile string // sftp专用私钥路径，支持~展开
}

var envVarPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}`)

// expandVars 展开值中的 ${VAR} / ${VAR:-default}；未定义且无默认值的变量置空。
// warnMissing只报告"哪个变量缺失"，绝不打印任何已存在的值（防止密码进日志）。
func expandVars(s string, warnMissing bool) string {
	return envVarPattern.ReplaceAllStringFunc(s, func(match string) string {
		groups := envVarPattern.FindStringSubmatch(match)
		name, fallback := groups[1], groups[2]
		if v, ok := os.LookupEnv(name); ok {
			return v
		}
		if warnMissing {
			log.Warnf("config: environment variable %s is not set and has no default; using empty value", name)
		}
		return fallback
	})
}

// expandHome 展开路径值开头的 ~ 为用户主目录
func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(p, "~"), "/"))
		}
	}
	return p
}

/*
loadHostConfig 按顺序寻找并解析config文件，返回首个存在的：
 1. --config/-c 显式指定的路径（经Options传入）
 2. TRANSFER_CONFIG 环境变量
 3. ./transfer.conf （当前目录就近约定，可选）
 4. os.UserConfigDir()/transfer/config （macOS: ~/Library/Application Support/...；Linux: ~/.config/...）

文件都不存在返回(nil,nil)，纯URI用法零依赖。显式指定的路径解析失败返回错误。
本函数只读不写：工具永远不会创建此文件，不会在家目录或任何位置产生配置垃圾。
*/
func loadHostConfig(explicit string) ([]HostEntry, error) {
	if explicit != "" {
		path := expandHome(explicit)
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("cannot read config %s: %w", path, err) // 显式指定的文件必须存在，typo不应被静默吞掉
		}
		entries, err := parseHostConfig(data)
		if err != nil {
			return nil, fmt.Errorf("invalid config %s: %w", path, err)
		}
		log.Debugf("loaded %d host config entry(ies) from %s", len(entries), path)
		return entries, nil
	}

	for _, path := range implicitHostConfigCandidates() {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("cannot read config %s: %w", path, err)
		}
		entries, err := parseHostConfig(data)
		if err != nil {
			return nil, fmt.Errorf("invalid config %s: %w", path, err)
		}
		log.Debugf("loaded %d host config entry(ies) from %s", len(entries), path)
		return entries, nil
	}
	return nil, nil
}

func implicitHostConfigCandidates() []string {
	var cands []string
	if env := os.Getenv("TRANSFER_CONFIG"); env != "" {
		cands = append(cands, expandHome(env))
	}
	cands = append(cands, "transfer.conf") // 相对路径，依赖当前工作目录
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		cands = append(cands, filepath.Join(dir, "transfer", "config"))
	}
	return cands
}

/*
parseHostConfig 解析ssh/config风格的块结构：

	# 仅整行注释；值内部（如密码里的'#'）不视为注释
	Host backup-alias second-alias    # Host行可跟多个token，开启新块
	    HostName   10.0.0.5           # 可省略，缺省用URI里的主机
	    Port       21                 # URI未指定端口时补全
	    User       ftpuser
	    Password   ${FTP_PW}          # 支持${VAR}与${VAR:-默认值}展开

关键字大小写不敏感；同一token出现在多个Host块时，首个匹配的块生效（ssh语义）。
*/
func parseHostConfig(data []byte) ([]HostEntry, error) {
	var entries []HostEntry
	for i, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue // 整行注释
		}

		// 行内注释约定：空格后的#起视为注释（docker-compose惯例）。
		// 密码里的'#'若未跟随在空格后则安全保留；变量展开发生在剥离之后，故${PW}的值不受影响。
		if idx := strings.Index(line, " #"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}

		fields := strings.Fields(line)
		key := strings.ToLower(fields[0])

		if key == "host" {
			if len(fields) < 2 {
				return nil, fmt.Errorf("line %d: Host requires at least one token", i+1)
			}
			var toks []string
			for _, f := range fields[1:] {
				if v := expandVars(f, false); v != "" {
					toks = append(toks, v)
				}
			}
			if len(toks) == 0 {
				return nil, fmt.Errorf("line %d: Host tokens expanded to nothing", i+1)
			}
			entries = append(entries, HostEntry{Tokens: toks})
			continue
		}

		if len(fields) < 2 {
			return nil, fmt.Errorf("line %d: directive %q is missing a value", i+1, fields[0])
		}
		if len(entries) == 0 {
			return nil, fmt.Errorf("line %d: directive %q appears before any Host block", i+1, fields[0])
		}

		e := &entries[len(entries)-1]
		val := strings.Join(fields[1:], " ") // ssh语义：值取到行尾，含空格的值无需引号
		switch key {
		case "hostname", "host_name":
			e.HostName = expandVars(val, true)
		case "port":
			e.Port = strings.TrimSpace(expandVars(val, false))
		case "user":
			e.User = expandVars(val, true)
		case "password":
			e.Password = expandVars(val, false) // 密码值缺失变量的告警同样给出（只报名字）
		case "identityfile", "identity_file", "identity":
			e.IdentityFile = expandHome(strings.TrimSpace(expandVars(val, false)))
		default:
			return nil, fmt.Errorf("line %d: unknown directive %q", i+1, fields[0])
		}
	}
	return entries, nil
}

// isIPLiteral 判断host是否为IP字面量（决定HostName地址替换是否安全：别名才替换）
func isIPLiteral(host string) bool {
	return net.ParseIP(strings.Trim(host, "[]")) != nil
}

/*
applyHostDefaults 按config条目补全端点缺失的连接信息。只填空、绝不覆盖URI里显式给出的值；
主机不是IP字面量且配置了HostName时执行地址替换（ssh别名语义，让 sftp://backup/... 直接可用）。
日志绝不输出密码内容。
*/
func applyHostDefaults(p *Proxy, entries []HostEntry) {
	if p == nil || len(entries) == 0 {
		return
	}

	for i := range entries {
		e := &entries[i]
		matched := false
		for _, tok := range e.Tokens {
			if strings.EqualFold(tok, p.Host) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}

		if e.User != "" && p.Username == "" {
			p.Username = e.User
			log.Debugf("host %s: user filled from config", p.Host)
		}
		if e.Password != "" && p.Password == "" {
			p.Password = e.Password
			log.Debugf("host %s: password filled from config (value hidden)", p.Host)
		}
		if e.Port != "" && p.Port == "" {
			p.Port = e.Port
		}
		if e.IdentityFile != "" && p.IdentityFile == "" {
			p.IdentityFile = e.IdentityFile
		}
		if !isIPLiteral(p.Host) && e.HostName != "" {
			log.Infof("resolving %s -> %s via config HostName", p.Host, e.HostName)
			p.Host = e.HostName
		}
		return // 首个匹配生效（ssh语义）
	}
}

// applyEnvDefaults 全局环境变量兜底：仅填充前面所有来源都没给出的字段
func applyEnvDefaults(p *Proxy) {
	if p == nil {
		return
	}
	if p.Username == "" {
		if u := os.Getenv(EnvUsername); u != "" {
			p.Username = u
		}
	}
	if p.Password == "" {
		if pw := os.Getenv(EnvPassword); pw != "" {
			p.Password = pw
		}
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
