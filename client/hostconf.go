package client

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/user"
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

// EnvUsername / EnvPassword 全局凭证兜底环境变量的名字；EnvProxy为全局代理兜底（最低优先级）
const (
	EnvUsername = "TRANSFER_USERNAME"
	EnvPassword = "TRANSFER_PASSWORD"
	EnvProxy    = "TRANSFER_PROXY"
)

// HostEntry config文件中的一个Host块（ssh/config语义的简化版）
type HostEntry struct {
	Tokens       []string // Host行的一个或多个别名/主机名token
	HostName     string   // 实际地址；URI主机不是IP字面量时用它替换，实现"别名当主机用"
	Port         string
	User         string
	Password     string
	IdentityFile string // sftp专用私钥路径，支持~展开
	Proxy        string // 该端点的代理URI（ssh://或socks5://…）；按端点生效，优先于全局-x/TRANSFER_PROXY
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

	for _, cand := range implicitHostConfigCandidates() {
		data, err := os.ReadFile(cand.path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil && !cand.lenient {
			return nil, fmt.Errorf("cannot read config %s: %w", cand.path, err)
		}
		if err != nil { // 宽容源（OpenSSH自身）读不动时降级跳过而非中断整个工具
			log.Warnf("skipping unreadable ssh config %s: %v", cand.path, err)
			continue
		}
		parse := parseHostConfig
		if cand.lenient {
			parse = parseHostConfigLenient // ~/.ssh/config专用：未知指令/结构问题宽容跳过（详见函数注释）
		}
		entries, perr := parse(data)
		if perr != nil && !cand.lenient {
			return nil, fmt.Errorf("invalid config %s: %w", cand.path, perr)
		}
		if perr != nil {
			log.Warnf("ssh config %s partially unusable (%v); continuing without it", cand.path, perr)
			continue
		}
		log.Debugf("loaded %d host config entry(ies) from %s", len(entries), cand.path)
		return entries, nil
	}
	return nil, nil
}

// implicitCandidate 一个候选配置文件及其解析模式。lenient=true仅用于OpenSSH自身的 ~/.ssh/config：
// 那是用户既有的、非为本工具书写的文件，宽容策略见parseHostConfigLenient；transfer专用文件永远严格。
type implicitCandidate struct {
	path    string
	lenient bool
}

func implicitHostConfigCandidates() []implicitCandidate {
	var cands []implicitCandidate
	if env := os.Getenv("TRANSFER_CONFIG"); env != "" {
		cands = append(cands, implicitCandidate{path: expandHome(env)})
	}
	cands = append(cands, implicitCandidate{path: "transfer.conf"}) // 相对路径，依赖当前工作目录
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		cands = append(cands, implicitCandidate{path: filepath.Join(dir, "transfer", "config")})
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		// 链尾兜底：OpenSSH自身的配置。让 sftp://<ssh别名> 直接吃用户既有条目，零复制维护。
		cands = append(cands, implicitCandidate{path: filepath.Join(home, ".ssh", "config"), lenient: true})
	}
	return cands
}

/*
parseHostConfigLenient ~/.ssh/config专用解析模式（对链上其他来源一律严格）。设计取舍：

  - 该文件由用户为OpenSSH书写，含大量本工具无关或无法映射的指令；未知指令跳过并记Debug日志，
    结构问题（块外游离行、缺token的Host等）同样降级——绝不因第三方语法的合理存在而让整个工具罢工。
  - 支持子集：Host/HostName/User/Port/IdentityFile（与严格模式同义），另将OpenSSH的 ProxyJump <host>[:port]
    映射为本工具的Proxy指令 ssh://<host>[:port]；多跳链式写法"a,b"不支持——告警后忽略该指令而非猜一条腿。
  - 遇到首个 Match 行立即停止解析：Match块按其条件语义只对匹配连接生效，继续按普通Host续读会把
    条件配置错安到所有主机头上；截断是最安全且可解释的行为（文档注明）。

严格模式的错误消息格式保持不变——transfer专用文件的typo依旧必须致命。
*/
func parseHostConfigLenient(data []byte) ([]HostEntry, error) {
	return parseHostConfigMode(data, true)
}

// jumpToProxyURI 把OpenSSH ProxyJump的单跳值转换为内部代理URI；不支持/空值返回""（调用方忽略该指令）。
func jumpToProxyURI(val string, lineNo int) string {
	val = strings.TrimSpace(strings.TrimPrefix(val, "|")) // OpenSSH允许"|ssh ..."命令前缀语法，剥掉便于取值
	if val == "" {
		return ""
	}
	if strings.ContainsAny(val, ", \t") { // 多跳链式或命令形式：不猜其中任何一条腿，整条指令忽略
		log.Warnf("line %d: multi-hop ProxyJump chain is not supported; directive ignored", lineNo)
		return ""
	}
	return "ssh://" + val
}

func parseHostConfigMode(data []byte, lenient bool) ([]HostEntry, error) {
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
				if lenient {
					log.Debugf("line %d: Host without tokens ignored", i+1)
					continue
				}
				return nil, fmt.Errorf("line %d: Host requires at least one token", i+1)
			}
			var toks []string
			for _, f := range fields[1:] {
				if v := expandVars(f, false); v != "" {
					toks = append(toks, v)
				}
			}
			if len(toks) == 0 {
				if lenient {
					log.Debugf("line %d: Host tokens expanded to nothing, block ignored", i+1)
					continue
				}
				return nil, fmt.Errorf("line %d: Host tokens expanded to nothing", i+1)
			}
			entries = append(entries, HostEntry{Tokens: toks})
			continue
		}

		if lenient && key == "match" {
			break // Match条件块：截断整个文件（见parseHostConfigLenient注释）
		}

		if len(fields) < 2 {
			if lenient {
				log.Debugf("line %d: directive %q without value ignored", i+1, fields[0])
				continue
			}
			return nil, fmt.Errorf("line %d: directive %q is missing a value", i+1, fields[0])
		}
		if len(entries) == 0 {
			if lenient {
				log.Debugf("line %d: %s outside any Host block ignored", i+1, key)
				continue
			}
			return nil, fmt.Errorf("line %d: directive %q appears before any Host block", i+1, fields[0])
		}

		e := &entries[len(entries)-1]
		val := strings.Join(fields[1:], " ") // ssh语义：值取到行尾，含空格的值无需引号
		switch key {
		case "hostname", "host_name":
			e.HostName = expandVars(val, true)
		case "port":
			e.Port = strings.TrimSpace(expandVars(val, true))
		case "user":
			e.User = expandVars(val, true)
		case "password":
			// 与其他字段一致地按名字告警缺失变量（绝不打印值）；旧版此处传false与注释意图相悖——
			// 密码变量缺失导致的匿名连接失败恰恰是最需要提示的场景。
			e.Password = expandVars(val, true)
		case "identityfile", "identity_file", "identity":
			e.IdentityFile = expandHome(strings.TrimSpace(expandVars(val, true)))
		case "proxy":
			// 代理URI支持${VAR}展开（跳板凭证可注入）；值含密码时告警也只报名字不报内容。
			e.Proxy = strings.TrimSpace(expandVars(val, true))
		case "proxyjump":
			if !lenient {
				return nil, fmt.Errorf("line %d: unknown directive %q (use the Proxy directive with a full URI in transfer config files; ProxyJump is only understood from ~/.ssh/config)", i+1, key)
			}
			if u := jumpToProxyURI(val, i+1); u != "" {
				e.Proxy = u // 单跳映射；链式/空值已告警并忽略
			}
		default:
			if lenient {
				log.Debugf("line %d: ssh directive %q not applicable here; ignored", i+1, key)
				continue
			}
			return nil, fmt.Errorf("line %d: unknown directive %q", i+1, key)
		}
	}
	return entries, nil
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
			e.Port = strings.TrimSpace(expandVars(val, true))
		case "user":
			e.User = expandVars(val, true)
		case "password":
			// 与其他字段一致地按名字告警缺失变量（绝不打印值）；旧版此处传false与注释意图相悖——
			// 密码变量缺失导致的匿名连接失败恰恰是最需要提示的场景。
			e.Password = expandVars(val, true)
		case "identityfile", "identity_file", "identity":
			e.IdentityFile = expandHome(strings.TrimSpace(expandVars(val, true)))
		case "proxy":
			// 代理URI支持${VAR}展开（跳板凭证可注入）；值含密码时告警也只报名字不报内容。
			e.Proxy = strings.TrimSpace(expandVars(val, true))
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

// applyDefaultSSHUser 补全链的最后一环：ssh端点在URI/config/env都没给出用户名时，
// 兜底为OS当前用户（保持旧版"-i ssh://host"零配置可用语义）。此默认必须发生在这里而不是
// CreateProxy内——后者会让Host块的 User 指令与 TRANSFER_USERNAME 对ssh scheme永远失效。
func applyDefaultSSHUser(p *Proxy) {
	if p == nil || p.Scheme != "ssh" || p.Username != "" {
		return
	}
	user, err := user.Current()
	if err != nil { // 取不到就留空，让后续认证阶段给出明确错误；不中断启动
		log.Debugf("cannot resolve current OS user for ssh default: %v", err)
		return
	}
	p.Username = user.Username
	log.Debugf("host %s: user defaulted to OS account", p.Host)
}

/*
findHostEntry 返回token匹配endpoint主机的首个Host块（大小写不敏感），与applyHostDefaults的
"首块生效"ssh语义保持一致。无匹配返回nil。
*/
func findHostEntry(entries []HostEntry, host string) *HostEntry {
	for i := range entries {
		e := &entries[i]
		for _, tok := range e.Tokens {
			if strings.EqualFold(tok, host) {
				return e
			}
		}
	}
	return nil
}

/*
pickEndpointProxy 为一个端点选出实际使用的代理（nil表示直连）。优先级链与凭证链同构：

	端点匹配Host块的 Proxy 指令  >  --proxy/-x 命令行显式值  >  $TRANSFER_PROXY 环境变量兜底

三个来源解析出的代理对象都继续走同一套补全链（config Host块 + TRANSFER_USERNAME/PASSWORD），
因此"跳板自身的凭证"同样可以完全不出现在命令行——与旧版-x行为向后兼容：
旧的 `-x ssh://host`（无user:pass）依赖配置/环境补全凭证的用法不受影响。

错误消息刻意不回显URI内容（可能内嵌密码）。
*/
func pickEndpointProxy(endpoint *Proxy, entries []HostEntry, flagURI string) (*Proxy, error) {
	if endpoint == nil {
		return nil, nil
	}

	// 1) 端点专属：匹配块的Proxy指令优先于任何全局值（显式按主机指定压过命令行）
	if e := findHostEntry(entries, endpoint.Host); e != nil && strings.TrimSpace(e.Proxy) != "" {
		p, err := CreateProxy(strings.TrimSpace(e.Proxy))
		if err != nil {
			return nil, fmt.Errorf("invalid Proxy value in config for host %s: %w", endpoint.Host, sanitizeURIErr(err))
		}
		applyHostDefaults(p, entries) // 跳板地址/凭证也可来自另一个Host块（如HostName别名解析）
		applyEnvDefaults(p)
		applyDefaultSSHUser(p)
		return p, nil
	}

	// 2) 全局：-x命令行 > TRANSFER_PROXY环境变量兜底
	uri := strings.TrimSpace(flagURI)
	source := "-x/--proxy"
	if uri == "" {
		uri = expandVars(strings.TrimSpace(os.Getenv(EnvProxy)), true) // ${VAR}在env值里同样可展开；只报名不报值
		source = "$" + EnvProxy
	}
	if uri == "" {
		return nil, nil // 任何来源都没给代理：保持直连语义，零行为变化
	}

	p, err := CreateProxy(uri)
	if err != nil {
		return nil, fmt.Errorf("failed to decode proxy from %s: %w", source, sanitizeURIErr(err))
	}
	applyHostDefaults(p, entries) // 与旧版InitClient对-x的resolveEndpoint等价：跳板凭证走同一补全链
	applyEnvDefaults(p)
	applyDefaultSSHUser(p)
	return p, nil
}

// sanitizeURIErr url.Error外层会打印原始URI（可能内嵌密码）；这里仅保留其嵌套的具体原因
// （如"invalid port ..."，不含URL原文），其余情况原样返回。诊断可用性与隐私兼顾。
func sanitizeURIErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return fmt.Errorf("%s (URI text withheld)", ue.Err)
	}
	return err
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
