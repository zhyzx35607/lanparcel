package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

func main() {
	root, err := findRepositoryRoot()
	if err != nil {
		fmt.Fprintln(os.Stderr, "分享页搜索冒烟验证失败：", err)
		os.Exit(1)
	}

	arguments := append([]string{"scripts/smoke_lanparcel_share_search.py"}, os.Args[1:]...)
	command := exec.Command("python3", arguments...)
	command.Dir = root
	command.Stdin = os.Stdin
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	if err := command.Run(); err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			os.Exit(exitError.ExitCode())
		}
		fmt.Fprintln(os.Stderr, "无法启动 Python 浏览器验证：", err)
		os.Exit(1)
	}
}

func findRepositoryRoot() (string, error) {
	directory, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("读取当前目录：%w", err)
	}
	for {
		if fileExists(filepath.Join(directory, "go.mod")) &&
			fileExists(filepath.Join(directory, "scripts", "smoke_lanparcel_share_search.py")) {
			return directory, nil
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			return "", errors.New("找不到仓库根目录")
		}
		directory = parent
	}
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
