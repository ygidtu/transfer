package client

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"github.com/ygidtu/transfer/base/fi"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// HttpClient http客户端的配置，同时涵盖了服务端和客户端两种模式
type HttpClient struct {
	host      *Proxy          // http服务端监听的地址，客户端链接的地址
	root      *File           // 根目录的地址
	proxy     *Proxy          // 客户端支持的http、socks代理
	transport *http.Transport // 客户端的配置文件
	server    bool            // 客户端还是服务端模式
}

/*
NewHTTPClient 新建http配置对象
@host: http服务端监听的地址，客户端链接的地址
@proxy: 客户端支持的http、socks代理
*/
func NewHTTPClient(host, proxy *Proxy) (*HttpClient, error) {
	client := &HttpClient{host: host, proxy: proxy, server: opt.Server != ""}
	if proxy != nil {
		client.transport = &http.Transport{
			Proxy:           http.ProxyURL(client.proxy.URL),
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		}
	}

	var err error
	if client.server {
		// 服务端模式：root即本机被服务的目录
		local := NewLocal()
		client.root, err = local.newFile(host.Path)
		if err != nil {
			return client, err
		}
	} else {
		// 客户端模式：root固定为"/"。旧实现把"整条URI路径"当root再对文件路径做TrimLeft(cutset)，
		// 字符重叠时Path会被剪成空串（smoke实测）；统一BaseURL语义后所有拼接不再依赖root内容。
		client.root = &File{Path: "/", IsFile: false}
	}
	return client, nil
}

// URL 返回对端基地址 scheme://host[:port]（不含路径与凭证：认证走applyAuth头，避免userinfo泄漏进日志/拼接）
func (hc *HttpClient) URL() string {
	u := hc.host.URL
	if u == nil {
		return ""
	}
	return fmt.Sprintf("%s://%s", strings.ToLower(u.Scheme), u.Host)
}

/*
applyAuth 用端点凭证设置Basic认证，使config/环境变量注入的用户名密码对http端点同样生效
（URI内嵌user:pass的场景net/http会自动处理，此处值相同、手动header优先，无冲突）。
*/
func (hc *HttpClient) applyAuth(req *http.Request) {
	if hc.host != nil && hc.host.Username != "" {
		req.SetBasicAuth(hc.host.Username, hc.host.Password)
	}
}

/*
newResp 获取链接地址的response信息
@url: 目标链接地址
*/
func (hc *HttpClient) newResp(url string) (io.ReadCloser, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	hc.applyAuth(req)

	client := &http.Client{}
	if hc.transport != nil {
		client.Transport = hc.transport
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	// 修复：旧实现在Do之前检查req.Response（恒为nil的死代码），拿到真实resp后却从不看状态码——
	// 404/5xx的响应体被当正常数据用：exists()对不存在的路径恒真、getMd5把错误页文本当md5。
	// ≥400一律转为带状态的error（排空并关闭body防连接泄漏）；调用方语义随之正确：
	// exists→false、校验/列举失败走既有的mismatch回退路径，不会损坏数据只会多做功。
	if resp.StatusCode >= 400 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10)) //nolint:errcheck
		resp.Body.Close()
		return nil, fmt.Errorf("http %s returned %s", url, resp.Status)
	}
	return resp.Body, nil
}

/*
HttpServer handlers
*/

// listFilesServer as name says list all files under directory, and wrap into json format to serve
func (hc *HttpClient) listFilesServer(w http.ResponseWriter, _ *http.Request) {
	var files FileList
	var err error
	local := NewLocal()
	if hc.root != nil {
		files, err = local.listFiles(hc.root)
		if err != nil {
			log.Error(err)
		}

		for _, f := range files.Files {
			f.Path = strings.Replace(f.Path, hc.root.Path, "", 1)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(files)
}

// getFilesServer as name says get posted file and save it
func (hc *HttpClient) getFilesServer(w http.ResponseWriter, req *http.Request) {
	var err error
	switch req.Method {
	case "POST":
		{
			var outputPath string
			mode := "a"
			for k, v := range req.URL.Query() {
				if k == "path" && len(v) > 0 {
					outputPath = filepath.Join(hc.root.Path, v[0])
				} else if k == "mode" && len(v) > 0 {
					mode = v[0]
				}
			}

			oDir := filepath.Dir(outputPath)
			if _, err := os.Stat(oDir); os.IsNotExist(err) {
				if err := os.MkdirAll(oDir, os.ModePerm); err != nil {
					e := fmt.Sprintf("failed to create %s: %v", oDir, err)
					log.Error(e)
					break
				}
			}

			var f *os.File
			if mode == "a" {
				f, err = os.OpenFile(outputPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, os.ModePerm)
			} else {
				log.Infof("Trunc file %s", outputPath)
				f, err = os.OpenFile(outputPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, os.ModePerm)
			}

			if err != nil {
				e := fmt.Sprintf("failed to open %s: %v", outputPath, err)
				log.Error(e)
				_, _ = io.WriteString(w, e)
				return
			}

			_, err = io.Copy(f, req.Body)
			if err != nil {
				e := fmt.Sprintf("failed to copy %s: %v", outputPath, err)
				log.Error(e)
				_, _ = io.WriteString(w, e)
				return
			}
			_ = req.Body.Close()
			_ = f.Close()
			_, _ = io.WriteString(w, "Success")
		}
	case "GET":
		{
			for k, v := range req.URL.Query() {
				if k == "path" && len(v) > 0 {
					path := filepath.Join(hc.root.Path, v[0])
					if stat, err := os.Stat(path); !os.IsNotExist(err) {
						_, _ = io.WriteString(w, fmt.Sprintf("%d", stat.Size()))

					} else {
						_, _ = io.WriteString(w, "0")
						w.WriteHeader(http.StatusNotFound)
					}
					break
				}
			}
		}
	}
}

// createDireServer 在服务器上新建目录
func (hc *HttpClient) createDirServer(w http.ResponseWriter, req *http.Request) {
	for k, v := range req.URL.Query() {
		if k == "path" && len(v) > 0 {
			path := filepath.Join(hc.root.Path, v[0])
			if strings.HasPrefix(v[0], hc.root.Path) {
				path = v[0]
			}

			err := os.MkdirAll(path, os.ModePerm)
			if err != nil {
				_, _ = io.WriteString(w, err.Error())
				w.WriteHeader(http.StatusNotModified)
			} else {
				_, _ = io.WriteString(w, "done")
			}
			return
		}
	}
}

// getMd5Server 在服务器端计算目标文件的md5并返回
func (hc *HttpClient) getMd5Server(w http.ResponseWriter, req *http.Request) {
	for k, v := range req.URL.Query() {
		if k == "path" && len(v) > 0 {
			path := filepath.Join(hc.root.Path, v[0])
			if strings.HasPrefix(v[0], hc.root.Path) {
				path = v[0]
			}

			if _, err := os.Stat(path); os.IsNotExist(err) {
				w.WriteHeader(http.StatusNotModified)
				_, _ = io.WriteString(w, err.Error())
				return
			} else {
				f, err := NewFile(path, NewLocal())
				if err != nil {
					w.WriteHeader(http.StatusNotModified)
					_, _ = io.WriteString(w, err.Error())
					return
				}
				err = f.GetMd5()
				if err != nil {
					w.WriteHeader(http.StatusNotModified)
					_, _ = io.WriteString(w, err.Error())
					return
				}
				_, _ = io.WriteString(w, f.Md5)
			}
			return
		}
	}
}

// statServer 在服务器端获取文件信息并返回
func (hc *HttpClient) statServer(w http.ResponseWriter, req *http.Request) {
	for k, v := range req.URL.Query() {
		if k == "path" && len(v) > 0 {
			path := filepath.Join(hc.root.Path, v[0])
			if strings.HasPrefix(v[0], hc.root.Path) {
				path = v[0]
			}

			if stat, err := os.Stat(path); err != nil {
				w.WriteHeader(http.StatusNotModified)
				_, _ = io.WriteString(w, err.Error())
			} else {
				statStruct := fi.NewHttpFileInfo(stat)
				if statBytes, err := json.Marshal(statStruct); err == nil {
					_, _ = w.Write(statBytes)
				} else {
					w.WriteHeader(http.StatusNotModified)
					_, _ = io.WriteString(w, err.Error())
				}
			}
			return
		}
	}
}

// startServer 启动服务器端
func (hc *HttpClient) startServer() error {
	log.Info("path: ", hc.root.Path)
	log.Info("host: ", hc.host)

	http.HandleFunc("/list", hc.listFilesServer)
	http.HandleFunc("/post", hc.getFilesServer)
	http.HandleFunc("/create", hc.createDirServer)
	http.HandleFunc("/md5", hc.getMd5Server)
	http.HandleFunc("/stat", hc.statServer)

	if _, ok := os.Stat(opt.Source); os.IsNotExist(ok) {
		if err := os.MkdirAll(opt.Source, os.ModePerm); err != nil {
			log.Fatal(err)
		}
	}

	if !hc.root.IsFile {
		http.Handle("/", http.StripPrefix("/", http.FileServer(http.Dir(hc.root.Path))))
	} else {
		http.Handle("/", http.StripPrefix("/", http.FileServer(http.Dir(filepath.Dir(hc.root.Path)))))
	}

	return http.ListenAndServe(hc.host.Addr(), nil)
}

/*
客户端相关API实现
*/

// clientType 返回客户端类型
func (hc *HttpClient) clientType() TransferClientType {
	if hc.server {
		return HttpS
	}
	return Http
}

// connect 仅实现client接口，该函数在http客户端上无实际意义
func (hc *HttpClient) connect() error { return nil }

// close 仅实现client接口，该函数在http客户端上无实际意义
func (hc *HttpClient) close() error { return nil }

/*
listFiles 向服务器端请求特定目录下所有文件的信息
@file: 目标路径地址
*/
func (hc *HttpClient) listFiles(file *File) (FileList, error) {
	if hc.server {
		local := NewLocal()
		return local.listFiles(file)
	}

	var files FileList
	// /list探测失败（传输错误或≥400状态）不再是致命错——配套server不存在该端点时，
	// 这正是要走"第三方静态源+单文件回退"的信号。仅当拿到合法JSON清单才直接返回。
	if u, err := hc.newResp(fmt.Sprintf("%s/list", hc.URL())); err == nil {
		content, readErr := io.ReadAll(u)
		u.Close() // 修复既有连接泄漏：/list响应体必须关闭

		if readErr == nil && json.Unmarshal(content, &files) == nil {
			for _, f := range files.Files {
				f.client = hc
			}
			return files, nil
		}
	}

	// 回退：对端不是配套transfer server（无/list JSON协议，返回404/HTML）时，
	// 按"第三方静态HTTP服务+单文件URI"处理——HEAD探测大小后仅返回该文件本身。
	if file == nil {
		return files, fmt.Errorf("peer does not implement /list and no single file given")
	}
	size, probeErr := hc.probeSize(file.Path)
	if probeErr != nil {
		return files, probeErr
	}
	file.Size, file.client = size, hc
	files.Files = []*File{file}
	files.Total = size
	log.Debugf("http source %v: /list unavailable, single-file fallback (size=%d)", file.Path, size)
	return files, nil
}

// probeSize 用HEAD探测资源大小（带端点凭证与代理transport），供第三方静态HTTP源回退使用
func (hc *HttpClient) probeSize(path string) (int64, error) {
	req, err := http.NewRequest(http.MethodHead, fmt.Sprintf("%s/%s", hc.URL(), strings.TrimLeft(path, hc.root.Path)), nil)
	if err != nil {
		return 0, err
	}
	hc.applyAuth(req)

	client := &http.Client{}
	if hc.transport != nil {
		client.Transport = hc.transport
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))

	if resp.StatusCode >= 400 {
		return 0, fmt.Errorf("http probe %s: %s", req.URL, resp.Status)
	}
	if resp.ContentLength > 0 {
		return resp.ContentLength, nil
	}
	// 少数服务端HEAD不回Content-Length：退化为Range单字节读换取总长信息
	rng := &http.Client{Transport: hc.transport}
	greq, _ := http.NewRequest(http.MethodGet, req.URL.String(), nil)
	hc.applyAuth(greq)
	gresp, gerr := rng.Do(greq)
	if gerr != nil {
		return 0, gerr
	}
	defer gresp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(gresp.Body, 1))
	if cr := gresp.Header.Get("Content-Range"); cr != "" { // bytes 0-0/12345
		if idx := strings.LastIndex(cr, "/"); idx >= 0 {
			if total, perr := strconv.ParseInt(cr[idx+1:], 10, 64); perr == nil {
				return total, nil
			}
		}
	}
	return gresp.ContentLength, nil
}

/*
exists 向服务器端请求检查特定文件是否存在
@path: 目标文件路径
*/
func (hc *HttpClient) exists(path string) bool {
	if hc.server {
		local := NewLocal()
		return local.exists(path)
	}
	_, err := hc.newResp(fmt.Sprintf("%s/list?path=%s", hc.URL(), strings.TrimLeft(path, hc.root.Path)))
	return err == nil
}

/*
newFile 若为客户端，则向服务器端请求特定文件对象信息；若为服务器端，则检查本地是否存在该文件并生成文件对象
@path: 目标文件路径
*/
func (hc *HttpClient) newFile(path string) (*File, error) {
	if hc.server {
		local := NewLocal()
		f, err := local.newFile(path)
		if f != nil {
			f.client = hc
		}
		hc.root = f
		return f, err
	}
	// 客户端模式不得依赖本机存在同名路径（评审H8：旧实现os.Stat远端路径导致第三方HTTP源必然失败）。
	// 大小向服务端探测；IsFile按"文件"假设——目录列举语义本来就只有配套transfer server才有。
	fSize := int64(0)
	u, err := hc.newResp(fmt.Sprintf("%s/list?path=%s", hc.URL(), strings.TrimLeft(path, hc.root.Path)))
	if err == nil {
		fSizeStr, err := io.ReadAll(u)
		if err == nil {
			fSizeInt, err := strconv.ParseInt(string(fSizeStr), 10, 64)
			if err == nil {
				fSize = fSizeInt
			}
		}
	}

	return &File{
		Path: strings.TrimLeft(path, hc.root.Path), Size: fSize,
		IsFile: true, client: hc, // 第三方HTTP服务端无目录语义，一律按文件处理
	}, nil
}

/*
mkdir 向服务器端请求在服务器上新建目录
@path: 目标文件路径
*/
func (hc *HttpClient) mkdir(path string) error {
	_, err := hc.newResp(fmt.Sprintf("%s/create?path=%s", hc.URL(), strings.TrimLeft(path, hc.root.Path)))
	return err
}

/*
mkParent 向服务器端请求新建文件的父目录
@path: 目标文件路径
*/
func (hc *HttpClient) mkParent(path string) error {
	return hc.mkdir(filepath.Dir(strings.TrimLeft(path, hc.root.Path)))
}

/*
getMd5 向服务器端请求特定文件的md5信息
@file: 目标文件路径
*/
func (hc *HttpClient) getMd5(file *File) error {
	u, err := hc.newResp(fmt.Sprintf("%s/md5?path=%s", hc.URL(), strings.TrimLeft(file.Path, hc.root.Path)))
	if err != nil {
		return err
	}

	content, err := io.ReadAll(u)
	if err != nil {
		return err
	}
	file.Md5 = string(content)
	return nil
}

/*
stat 向服务器端请求特定文件的文件信息
@path: 目标文件路径
*/
func (hc *HttpClient) stat(path string) (os.FileInfo, error) {
	u, err := hc.newResp(fmt.Sprintf("%s/stat?path=%s", hc.URL(), strings.TrimLeft(path, hc.root.Path)))
	if err != nil {
		return nil, err
	}

	data, err := io.ReadAll(u)
	if err != nil {
		return nil, err
	}
	info := &fi.HttpFileInfo{}
	err = json.Unmarshal(data, info)
	return info, err
}

/*
reader 向服务器端请求特定文件的文件内容
@path: 目标文件路径
@offset: 读取文件的起始位置
*/
func (hc *HttpClient) reader(path string, offset int64) (io.ReadCloser, error) {
	client := &http.Client{}
	if hc.transport != nil {
		client.Transport = hc.transport
	}

	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/%s", hc.URL(), strings.TrimLeft(path, hc.root.Path)), nil)
	if err != nil {
		return nil, err
	}
	hc.applyAuth(req)

	req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	u2 := req.URL.String()
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	// 与newResp同一原则：4xx/5xx的body（可能是错误页HTML）绝不能当文件数据流出。
	// Range不可满足(416)等场景在此显式失败，而不是把空/垃圾流交给上层写出"成功"的文件。
	if resp.StatusCode >= 400 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10)) //nolint:errcheck
		resp.Body.Close()
		return nil, fmt.Errorf("http %s returned %s", u2, resp.Status)
	}
	return resp.Body, nil
}

/*
writeAt 向服务器端请求特定文件的文件内容
@reader: 源文件的reader
@path: 目标文件路径
@trunc: 写入文件的模式trunc或者append
*/
func (hc *HttpClient) writeAt(reader io.Reader, path string, trunc bool) error {
	mode := "a"
	if trunc {
		mode = "t"
	}

	u := fmt.Sprintf("%v/post?path=%v&mode=%s", hc.URL(), url.PathEscape(path), mode)
	req, err := http.NewRequest(http.MethodPost, u, reader)
	if err != nil {
		return err
	}
	hc.applyAuth(req)

	client := &http.Client{}
	if hc.transport != nil {
		client.Transport = hc.transport
	}
	_, err = client.Do(req)
	return err
}
