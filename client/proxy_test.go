package client

import (
	"testing"
)

func TestCreateProxyParsing(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		scheme   string
		host     string
		port     string
		user     string
		password string
		path     string
	}{
		{
			name: "http with credentials", input: "http://user:pass@1.2.3.4:8080/a/b",
			scheme: "http", host: "1.2.3.4", port: "8080", user: "user", password: "pass", path: "/a/b",
		},
		{
			name: "scheme normalized to lowercase", input: "FTP://host/dir",
			scheme: "ftp", host: "host", port: "", user: "", password: "", path: "/dir",
		},
		{
			name: "empty path defaults to slash", input: "s3://profile/",
			scheme: "s3", host: "profile", path: "/",
		},
		{
			// 已知怪癖：url.Parse不会把裸"s3"识别为scheme，而是相对路径。
			// InitClient随后会将无"://"的目标absolutize为file://，即"-o s3"当前按本地目录处理。
			// README中`s3`直推bucket的示例与实现不符；修复需显式scheme识别层（会影响URI语义），
			// 本测试锁定现状防止意外漂移，正式修复见后续计划。
			name: "bare s3 parses as relative path (known quirk)", input: "s3",
			scheme: "", host: "", path: "s3",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := CreateProxy(c.input)
			if err != nil {
				t.Fatal(err)
			}
			if p.Scheme != c.scheme || p.Host != c.host || p.Port != c.port ||
				p.Username != c.user || p.Password != c.password || p.Path != c.path {
				t.Fatalf("CreateProxy(%q) = %+v, want {%s %s %s %s %s %s}",
					c.input, *p, c.scheme, c.host, c.port, c.user, c.password, c.path)
			}
		})
	}
}

func TestCreateProxyInvalidURL(t *testing.T) {
	if _, err := CreateProxy("://bad"); err == nil {
		t.Fatal("expected error for malformed URI")
	}
}
