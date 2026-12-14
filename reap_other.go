//go:build !linux

package main

// startZombieReaper 非 Linux 平台不需要(容器场景只在 Linux)。
func startZombieReaper() {}
