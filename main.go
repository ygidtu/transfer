package main

import (
	"github.com/ygidtu/transfer/base"
	"github.com/ygidtu/transfer/client"
	"os"
	"time"
)

var (
	// version and build info
	buildStamp string
	gitHash    string
	goVersion  string
	version    string
)

const daemonRunAt = "12:30"

/*
runDaemon 每天在固定本地时间(hour:min)执行一次传输。

替换此前依赖的 whiteshtef/clockwork（fork，最后更新2020年），语义保持一致：
错过触发点则顺延到下一个周期；使用可被信号中断的timer而非sleep轮询。
*/
func runDaemon(cli *client.Transfer, hour, min int) {
	for {
		now := time.Now()
		next := time.Date(now.Year(), now.Month(), now.Day(), hour, min, 0, 0, now.Location())
		if !next.After(now) {
			next = next.AddDate(0, 0, 1)
		}

		base.SugaredLog.Infof("daemon: next transfer scheduled at %s", next.Format(time.RFC3339))
		timer := time.NewTimer(time.Until(next))
		<-timer.C
		timer.Stop()

		cli.Start()
	}
}

func main() {
	var opt = base.InitOptions()
	if opt.Version {
		base.SugaredLog.Infof("Current version: %s", version)
		base.SugaredLog.Infof("Git Commit Hash: %s", gitHash)
		base.SugaredLog.Infof("UTC Build Time : %s", buildStamp)
		base.SugaredLog.Infof("Golang Version : %s", goVersion)
		os.Exit(0)
	}

	// check the number of threads to use
	if opt.Concurrent < 1 {
		opt.Concurrent = 1
	}

	// check the input source and target
	if opt.Source == "" {
		base.SugaredLog.Fatal("please set source file/directory")
	}

	// --server模式只提供目录服务，不参与任何输出端写入——豁免target必填（2026-12-15修复：
	// 旧gate无条件要求-o，导致配对服务端命令必须塞一个无意义的占位路径）
	if opt.Target == "" && opt.Server == "" {
		base.SugaredLog.Fatal("please set target file/directory")
	}

	// init service
	cli, err := client.InitClient(opt)
	if err != nil {
		base.SugaredLog.Fatal(err)
	}

	if opt.Daemon {
		runDaemon(cli, 12, 30)
	} else {
		cli.Start()
	}
}
