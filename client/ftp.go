package client

import (
	"crypto/md5"
	"fmt"
	"github.com/jlaffaye/ftp"
	"github.com/ygidtu/transfer/base/fi"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// FtpClient 连接的配置
type FtpClient struct {
	Host   *Proxy
	Client *ftp.ServerConn
}

/*
NewFtp 新建新的ftp客户端
@host: ftp的地址
*/
func NewFtp(host *Proxy) *FtpClient {
	if host.Port == "" {
		host.Port = "21"
	}

	// 纯构造不自连；连接统一由clientFromProxy单一入口执行（与sftp双拨同病修复：旧版在此自连后调用点又再连一次，每次白泄漏一个ServerConn）
	return &FtpClient{Host: host}
}

// clientType 返回客户端类型
func (_ *FtpClient) clientType() TransferClientType { return Ftp }

// connect 连接至ftp服务器
func (fc *FtpClient) connect() error {
	c, err := ftp.Dial(fc.Host.Addr(), ftp.DialWithTimeout(5*time.Second))
	if err != nil {
		return err
	}

	if fc.Host.Username != "" && fc.Host.Password != "" {
		err = c.Login(fc.Host.Username, fc.Host.Password)
		if err != nil {
			return err
		}
	}

	fc.Client = c
	return nil
}

// close 退出ftp
func (fc *FtpClient) close() error {
	return fc.Client.Quit()
}

// listFiles 列出ftp上特定目录下的所有文件
func (fc *FtpClient) listFiles(file *File) (FileList, error) {
	files := FileList{Files: []*File{}}

	stat, err := fc.stat(file.Path)
	if err != nil {
		return files, err
	}

	if !stat.IsDir() {
		f, err := fc.newFile(file.Path)
		if err != nil {
			return files, err
		}
		files.Files = append(files.Files, f)
		files.Total += f.Size
	} else {
		// walk a directory
		walker := fc.Client.Walk(file.Path)

		for walker.Next() {
			e := walker.Stat()
			if opt.Skip && e.Name != "." && e.Name != "./" && strings.HasPrefix(e.Name, ".") {
				continue
			}
			if e.Type == ftp.EntryTypeFile {
				files.Files = append(
					files.Files,
					&File{Path: e.Name, Size: int64(e.Size), ModUnix: e.Time.Unix(), IsFile: true, client: fc},
				)
				files.Total += int64(e.Size)
			} else if e.Type == ftp.EntryTypeLink {
				files.Files = append(
					files.Files,
					&File{Path: e.Name, Size: int64(e.Size), ModUnix: e.Time.Unix(), IsFile: true, client: fc},
				)
				files.Total += int64(e.Size)
			}
		}

		if walker.Err() != nil {
			return files, walker.Err()
		}
	}
	return files, nil
}

// exists check whether file or directory exists
func (fc *FtpClient) exists(path string) bool {
	_, err := fc.stat(path)
	return !os.IsNotExist(err)
}

/*
lstat FTP元信息的三级探测（各服务器MLSD/LIST语义差异大，单靠一种会误报不存在）：
 1. FileSize(SIZE命令)——对常规文件是权威判定；
 2. LIST父目录按basename找条目——覆盖"路径本身是目录"与不支持SIZE的服务端；
 3. 直接LIST全路径兜底。

旧实现只有第③级：MLSD语义下列不到自身条目，pyftpdlib上单文件源必然"file does not exist"（smoke实测）。
*/
func (fc *FtpClient) lstat(path string) (fs.FileInfo, error) {
	if path == "" || path == "/" {
		return fi.FtpFileInfo{Root: true}, nil
	}
	base := filepath.Base(path)

	if sz, err := fc.Client.FileSize(path); err == nil && sz >= 0 {
		return fi.FtpFileInfo{File: &ftp.Entry{Name: base, Size: uint64(sz), Type: ftp.EntryTypeFile}}, nil
	}

	for _, dir := range []string{filepath.Dir(path), path} {
		ents, err := fc.Client.List(dir)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if e.Name == base || (e.Name == "." && filepath.Clean(dir) == filepath.Clean(path)) {
				return fi.FtpFileInfo{File: e}, nil
			}
		}
	}
	return nil, os.ErrNotExist
}

// newFile 新建新的ftp文件对象
func (fc *FtpClient) newFile(path string) (*File, error) {
	info, err := fc.lstat(path)
	if err != nil || info == nil {
		return &File{Path: path, Size: 0, client: fc, IsFile: true}, os.ErrNotExist
	}

	mod := int64(0)
	size := int64(0)
	isFile := true
	if ffi, ok := info.(fi.FtpFileInfo); ok && ffi.File != nil {
		size = int64(ffi.File.Size)
		isFile = ffi.File.Type == ftp.EntryTypeFile || ffi.File.Type == ftp.EntryTypeLink
		mod = ffi.File.Time.Unix()
	} else if !info.IsDir() {
		size = info.Size()
		mod = info.ModTime().Unix()
	}

	return &File{Path: path, Size: size, ModUnix: mod, IsFile: isFile, client: fc}, nil
}

// mkdir as name says
func (fc *FtpClient) mkdir(path string) error {
	_, err := fc.stat(path)
	if err != nil {
		return fc.Client.MakeDir(path)
	}
	return nil
}

// MkParent make parent directory of path
func (fc *FtpClient) mkParent(path string) error {
	return fc.mkdir(filepath.Dir(path))
}

/*
reader 提供ftp服务器上特定文件的reader
@path: 文件路径
@offset: 文件的特定位置开始读取
*/
func (fc *FtpClient) reader(path string, offset int64) (io.ReadCloser, error) {
	if ok := fc.exists(path); !ok {
		return nil, os.ErrNotExist
	}
	log.Debugf("FTP retr %v from %v", path, offset)
	return fc.Client.RetrFrom(path, uint64(offset))
}

/*
writeAt 向服务器上某个文件的特定位置写入数据
@reader: 源文件的reader
@path: 写入对象的地址
@trunc: 写入的模式为trunc还是append
*/
func (fc *FtpClient) writeAt(reader io.Reader, path string, trunc bool) error {
	offset := 0
	if !trunc {
		stat, err := fc.stat(path)
		if err == nil {
			offset = int(stat.Size())
		}
	}
	return fc.Client.StorFrom(path, reader, uint64(offset))
}

/*
getMd5 获取服务器上小文件的完整md5和大文件的头尾md5
@file: 服务器上文件对象
*/
func (fc *FtpClient) getMd5(file *File) error {
	stat, err := fc.stat(file.Path)
	if os.IsNotExist(err) || stat == nil {
		return nil
	}

	var data []byte
	if stat.Size() < fileSizeLimit {
		r, err := fc.reader(file.Path, 0)
		if err != nil {
			return err
		}
		defer r.Close()
		data, err = io.ReadAll(r)
		if err != nil {
			return err
		}
	} else {
		// ReadFull确保头尾各读满capacity/2字节；尾部chunk此前缺失读取导致大文件校验恒不相等(H1)
		data = make([]byte, capacity)

		r, err := fc.reader(file.Path, 0)
		if err != nil {
			return err
		}
		_, readErr := io.ReadFull(r, data[:capacity/2])
		r.Close()
		if readErr != nil {
			return readErr
		}

		tail, err := fc.reader(file.Path, stat.Size()-capacity/2)
		if err != nil {
			return err
		}
		defer tail.Close()
		if _, err := io.ReadFull(tail, data[capacity/2:]); err != nil {
			return err
		}
	}

	file.Md5 = fmt.Sprintf("%x", md5.Sum(data))
	return nil
}

/*
stat 获取服务器上特定文件信息（统一走三级探测的lstat）
@path: 文件路径
*/
func (fc *FtpClient) stat(path string) (fs.FileInfo, error) {
	return fc.lstat(path)
}
