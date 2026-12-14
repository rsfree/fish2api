//go:build linux

package main

import (
	"os"
	"syscall"
	"time"
)

// startZombieReaper 容器里 Go 进程是 PID1 时,负责收割被收养的孤儿进程(Chrome 子进程退出后留下的僵尸)。
// 有 tini/--init(如 compose 的 init: true)时 PID1 是 init,由它负责,这里不启动,避免和 os/exec 抢子进程状态。
func startZombieReaper() {
	if os.Getpid() != 1 {
		return
	}
	go func() {
		time.Sleep(5 * time.Second) // 避开启动期 browserBin --version 这类短命 os/exec 调用
		for {
			for {
				var ws syscall.WaitStatus
				pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
				if pid <= 0 || err != nil {
					break
				}
			}
			time.Sleep(5 * time.Second)
		}
	}()
}
