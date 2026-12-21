package client

import (
	"fmt"
	"github.com/ygidtu/transfer/base"
	"go.uber.org/zap"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

var (
	log           *zap.SugaredLogger
	opt           *base.Options
	capacity      = int64(2000)
	fileSizeLimit = int64(10 * 1024 * 1024)
)

// TransferClientType 自定义的客户端类型
type TransferClientType string

const (
	NoClient = "no-client"
	Aws      = "aws-s3"
	Sftp     = "sftp"
	Ftp      = "ftp"
	Http     = "http-client"
	HttpS    = "http-server"
	Local    = "local-client"
)

// Client 客户端的接口
type Client interface {
	clientType() TransferClientType                          // 返回客户端类型
	connect() error                                          // 实现客户端的链接功能
	close() error                                            // 关闭客户端
	listFiles(src *File) (FileList, error)                   // 列出特定目录下的所有文件
	exists(path string) bool                                 // 文件或文件夹是否存在
	newFile(path string) (*File, error)                      // 根据客户端类型新建新的File
	mkdir(path string) error                                 // 新建新的目录
	mkParent(path string) error                              // 新建新的父目录
	getMd5(file *File) error                                 // 获取不同客户端上文件的md5
	reader(path string, offset int64) (io.ReadCloser, error) // 不同客户端上文件的reader
	writeAt(reader io.Reader, path string, trunc bool) error // 在不同客户端文件的特定位置写入数据
	stat(path string) (os.FileInfo, error)                   // 获取不同客户端上的文件信息
}

/*
localFileURIIfNeeded 为裸本地路径生成正确的file:// URI；含"://"的远程URI原样返回。

旧实现直接 fmt.Sprintf("file://%s", abs)：Windows下abs形如 C:\Users\...，
反斜杠+单字母盘符会让url.Parse报 invalid port 而FATAL（Windows实机冒烟测试复现）。
POSIX输出与旧版逐字节一致（三斜杠形态），零回归。
*/
func localFileURIIfNeeded(p string) string {
	if strings.Contains(p, "://") {
		return p
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return p // 让后续CreateProxy给出带指引的报错，而不是静默吞掉
	}

	s := filepath.ToSlash(abs)
	if isWindowsDrive(s) {
		return "file:///" + s // file:///C:/a/b：空host+路径形态，url.Parse合法
	}
	if !strings.HasPrefix(s, "/") {
		s = "/" + s
	}
	return "file://" + s
}

// isWindowsDrive 判断ToSlash后的绝对路径是否形如 C:/...（盘符形式）
func isWindowsDrive(slashPath string) bool {
	return len(slashPath) >= 3 && isASCIILetter(slashPath[0]) && slashPath[1] == ':' && slashPath[2] == '/'
}

func isASCIILetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

/*
windowsDriveToNative 把 file URI解析出的 "/C:/a/b" 还原为 "C:\a\b"（纯函数，跨平台可测）。
normalizeWindowsDrivePath 仅在实际运行于Windows时应用它；其余平台原样返回。
*/
func windowsDriveToNative(path string) string {
	if len(path) < 4 || path[0] != '/' || !isASCIILetter(path[1]) || path[2] != ':' {
		return path
	}
	return filepath.FromSlash(path[1:]) // "/C:/a/b" -> "C:\a\b"
}

func normalizeWindowsDrivePath(path string) string {
	if runtime.GOOS != "windows" {
		return path
	}
	return windowsDriveToNative(path)
}

/*
clientFromProxy 根据host和proxy信息新建对应的客户端
@host: 客户端的地址
@proxy: 客户端的代理
@bucket: aws特定的bucket信息，可选项
*/
func clientFromProxy(host, proxy *Proxy, bucket string) (Client, error) {
	var client Client
	var err error
	if host.Scheme == "file" {
		return NewLocal(), nil
	} else if host.Scheme == "ssh" || host.Scheme == "sftp" {
		// sftp:// 是文档与用户习惯写法，与 ssh:// 等价接入同一实现；
		// 私钥优先级：config的IdentityFile > --rsa/默认链路
		client = NewSftp(host, proxy, firstNonEmpty(host.IdentityFile, opt.IdRsa), opt.Scp, opt.Concurrent)
	} else if host.Scheme == "ftp" {
		client = NewFtp(host)
	} else if strings.Contains(host.Scheme, "http") {
		client, err = NewHTTPClient(host, proxy)
	} else if host.Scheme == "s3" {
		client, err = NewS3Client(host, proxy, bucket)
	}

	if client == nil {
		return nil, fmt.Errorf("unsupported scheme = %s", host.Scheme)
	} else if err != nil {
		return nil, err
	}

	// 唯一连接入口：各构造函数均为纯构造不自连；失败在此统一以error上行，交由main的退出路径处理
	err = client.connect()
	return client, err
}

/*
InitClient 初始化客户端
@option: 命令行参数
*/
func InitClient(option *base.Options) (*Transfer, error) {
	log = base.SugaredLog
	opt = option
	var err error

	hostEntries, cfgErr := loadHostConfig(opt.Config)
	if cfgErr != nil {
		return nil, cfgErr // 显式指定的config有问题时立即报错，而不是静默忽略凭证
	}
	// resolveEndpoint 对每个端点执行统一的补全链：URI > config文件 > 全局环境变量
	resolveEndpoint := func(p *Proxy) {
		applyHostDefaults(p, hostEntries)
		applyEnvDefaults(p)
		applyDefaultSSHUser(p) // ssh零配置语义保留：显式来源全部落空后才兜底OS用户
	}
	// pickProxy 按端点选代理（优先级见pickEndpointProxy）：config的Host块Proxy指令 > -x > $TRANSFER_PROXY。
	// 旧版"全局单一proxy变量共享三处客户端"由此升级为每端点独立解析，直连语义在无任何来源时保持不变。
	pickProxy := func(p *Proxy) (*Proxy, error) { return pickEndpointProxy(p, hostEntries, opt.Proxy) }

	// parseEndpoint 统一端点入口：具名别名（alias:/path 或裸alias命中配置块）优先展开；
	// 其余输入走既有URI/本地路径语义——两种世界互不干扰，别名错误绝不回落成本地路径。
	parseEndpoint := func(raw string) (*Proxy, error) {
		if p, handled, aerr := resolveEndpointAlias(raw, hostEntries); handled || aerr != nil {
			return p, aerr
		}
		return CreateProxy(localFileURIIfNeeded(raw))
	}

	sourceP, err := parseEndpoint(opt.Source)
	if err != nil {
		return nil, fmt.Errorf("failed to decode source path: %v", err)
	}
	resolveEndpoint(sourceP)

	sourceProxy, err := pickProxy(sourceP)
	if err != nil {
		return nil, fmt.Errorf("proxy for source endpoint: %v", err)
	}
	sourceClient, err := clientFromProxy(sourceP, sourceProxy, opt.Bucket)
	if err != nil {
		return nil, fmt.Errorf("failed to create client for source path: %v", err)
	}

	source, err := NewFile(sourceP.Path, sourceClient)
	if err != nil {
		return nil, fmt.Errorf("failed to get source file/directory: %v", err)
	}

	if opt.Server != "" {
		if !strings.HasPrefix(opt.Server, "http") {
			opt.Server = fmt.Sprintf("http://%s", opt.Server)
		}
		server, err := CreateProxy(opt.Server)
		if err != nil {
			return nil, fmt.Errorf("failed to decode server host url: %v", err)
		}
		resolveEndpoint(server)
		serverProxy, err := pickProxy(server)
		if err != nil {
			return nil, fmt.Errorf("proxy for server endpoint: %v", err)
		}
		serverClient, err := clientFromProxy(server, serverProxy, "")
		if err != nil {
			return nil, fmt.Errorf("failed to create client for server endpoint: %v", err)
		}
		source, err = NewFile(sourceP.Path, serverClient)
		if err != nil {
			return nil, fmt.Errorf("failed to get source via server endpoint: %v", err)
		}

		return &Transfer{concurrent: option.Concurrent, source: source}, nil
	} else {
		// 库级同构契约：传输模式必须有target（CLI gate之外的第二道防线，直调InitClient的调用方同样受保护）；
		// server模式已在上面提前返回，不会走到这里。旧版的"空target默认为source"是gate放行的死代码，移除。
		if opt.Target == "" {
			return nil, fmt.Errorf("please set target file/directory")
		}

		targetP, err := parseEndpoint(opt.Target)
		if err != nil {
			return nil, fmt.Errorf("failed to decode target path: %v", err)
		}
		resolveEndpoint(targetP)

		targetProxy, err := pickProxy(targetP)
		if err != nil {
			return nil, fmt.Errorf("proxy for target endpoint: %v", err)
		}
		targetClient, err := clientFromProxy(targetP, targetProxy, opt.Bucket)
		if err != nil {
			return nil, fmt.Errorf("failed to create client for target path: %v", err)
		}

		target, err := NewFile(targetP.Path, targetClient)
		if err != nil {
			return nil, fmt.Errorf("failed to get target file/directory: %v", err)
		}

		// 续传状态账本：下载放目标目录、上传放回输入目录；无适用位置时降级为旧行为
		state, stateErr := NewStateStore(source, target)
		if stateErr != nil {
			log.Warnf("state ledger disabled: %v", stateErr)
		}

		return &Transfer{concurrent: option.Concurrent, source: source, target: target, state: state}, nil
	}
}
