package client

import (
	"fmt"
	"net/url"
	"strings"
)

/*
Proxy 用于处理所有自定义链接和代理链接，基本参考golang的net/url中的URL结构
支持的链接格式为
schema://[user:password]/host:port/path

凭证也可来自config文件或环境变量（见hostconf.go），此时URI无需内嵌敏感信息：
密码里的 @ : / # 等特殊字符不再需要percent-编码塞进命令行。
*/
type Proxy struct {
	Host     string
	Port     string
	Username string
	Password string
	Scheme   string
	URL      *url.URL // 地址对应的url.URL对象
	Path     string

	// IdentityFile sftp私钥路径，由config的IdentityFile补全（空则走--rsa/默认链路）
	IdentityFile string

	// keepalive调节（-1=未设置走内置默认；0对Interval=显式关闭探测）。哨兵必须显式初始化，
	// 见CreateProxy——Go零值0会被误读为"显式关闭"。
	ServerAliveInterval int
	ServerAliveCountMax int
}

/*
CreateProxy creates a new Proxy by string
@proxy: 链接字符串
*/
func CreateProxy(proxy string) (*Proxy, error) {
	u, err := url.Parse(proxy)
	if err != nil {
		return nil, fmt.Errorf(
			"invalid URI %q: %w; if the password contains special characters (@ : / # ? etc), "+
				"either percent-encode them (e.g. @ -> %%40) or keep credentials out of the command line "+
				"via a config file (--config/-c, TRANSFER_CONFIG, ssh/config style) or %s/%s env vars",
			proxy, err, EnvUsername, EnvPassword)
	}

	password, _ := u.User.Password()
	p := &Proxy{
		Host:     u.Hostname(),
		Port:     u.Port(),
		Username: u.User.Username(),
		Password: password,
		Scheme:   strings.ToLower(u.Scheme),
		URL:      u,
		Path:     normalizeWindowsDrivePath(u.Path), // Windows盘符file URI还原，POSIX无操作

		// keepalive哨兵：-1=未配置（消费端解析为内置默认15s/3）。必须显式置位——见Proxy字段注释。
		ServerAliveInterval: -1,
		ServerAliveCountMax: -1,
	}

	if p.Path == "" {
		p.Path = "/"
	}

	// ssh端口兜底保留在此；但"用户名缺省为OS当前用户"已移出——它必须排在 config/环境变量补全之后，
	// 见 hostconf.go 的 applyDefaultSSHUser（提前默认会让 Host块的 User 与 TRANSFER_USERNAME 永远失效）。
	if p.Scheme == "ssh" && p.Port == "" {
		p.Port = "22"
	}

	return p, nil
}

// Addr 返回host:port格式的地址
func (p *Proxy) Addr() string {
	return fmt.Sprintf("%s:%v", p.Host, p.Port)
}
