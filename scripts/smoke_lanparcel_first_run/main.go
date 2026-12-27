package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const startupTimeout = 20 * time.Second

type runningServer struct {
	command *exec.Cmd
	done    chan struct{}
	exitErr error
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "首次启动浏览器冒烟失败：", err)
		os.Exit(1)
	}
}

func run() error {
	repoRoot, err := findRepoRoot()
	if err != nil {
		return err
	}
	head, err := gitHead(repoRoot)
	if err != nil {
		return err
	}
	evidenceDir, err := os.MkdirTemp(os.TempDir(), "lanparcel-首次启动冒烟-")
	if err != nil {
		return fmt.Errorf("创建临时证据目录失败：%w", err)
	}
	logPath := filepath.Join(evidenceDir, "run.log")
	log := func(format string, values ...any) {
		line := fmt.Sprintf(format, values...) + "\n"
		_ = os.WriteFile(logPath, append(readFile(logPath), []byte(line)...), 0o600)
		fmt.Print(line)
	}
	log("最终提交：%s", head)
	log("证据目录：%s", evidenceDir)

	buildDir := filepath.Join(evidenceDir, "build")
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		return fmt.Errorf("创建构建目录失败：%w", err)
	}
	binaryPath := filepath.Join(buildDir, "lanparcel")
	log("执行：go build -o %s .", binaryPath)
	build := exec.Command("go", "build", "-o", binaryPath, ".")
	build.Dir = repoRoot
	if output, err := build.CombinedOutput(); err != nil {
		log("构建失败：%s", strings.TrimSpace(string(output)))
		return fmt.Errorf("构建正式程序失败：%w", err)
	}
	log("构建正式程序：通过")

	workingDir := filepath.Join(evidenceDir, "独立 空目录")
	if err := os.MkdirAll(workingDir, 0o755); err != nil {
		return fmt.Errorf("创建隔离工作目录失败：%w", err)
	}
	isolatedBinary := filepath.Join(workingDir, "lanparcel")
	if err := copyFile(binaryPath, isolatedBinary); err != nil {
		return fmt.Errorf("复制正式程序失败：%w", err)
	}
	if err := os.Chmod(isolatedBinary, 0o755); err != nil {
		return fmt.Errorf("设置程序权限失败：%w", err)
	}
	log("隔离工作目录：%s", workingDir)

	server, accessURL, err := startServer(isolatedBinary, workingDir)
	if err != nil {
		return err
	}
	defer server.stop()
	shareDir := filepath.Join(workingDir, "share")
	if info, err := os.Stat(shareDir); err != nil || !info.IsDir() {
		return errors.New("程序未在独立工作目录自动创建默认 share 目录")
	}
	log("正式二进制启动与默认 share 目录：通过")

	fixtureDir := filepath.Join(evidenceDir, "输入文件")
	if err := os.MkdirAll(fixtureDir, 0o755); err != nil {
		return fmt.Errorf("创建输入文件目录失败：%w", err)
	}
	fixturePath := filepath.Join(fixtureDir, "首次 取件 样例.bin")
	fixture := []byte("Lanparcel 单文件首次启动浏览器取件验证。\n二进制内容：\x00\x01\xfe\xff\n")
	if err := os.WriteFile(fixturePath, fixture, 0o600); err != nil {
		return fmt.Errorf("写入上传样例失败：%w", err)
	}
	log("浏览器上传样例：%s（%d 字节）", filepath.Base(fixturePath), len(fixture))

	python := exec.Command("python3", filepath.Join(repoRoot, "scripts", "smoke_lanparcel_first_run", "browser.py"))
	python.Dir = repoRoot
	python.Env = append(os.Environ(),
		"LANPARCEL_SMOKE_ACCESS_URL="+accessURL,
		"LANPARCEL_SMOKE_EVIDENCE_DIR="+evidenceDir,
		"LANPARCEL_SMOKE_FIXTURE="+fixturePath,
		"LANPARCEL_SMOKE_HEAD="+head,
	)
	log("执行：go run ./scripts/smoke_lanparcel_first_run（真实 Chromium）")
	output, err := python.CombinedOutput()
	output = redactAccessToken(output, accessURL)
	if len(output) > 0 {
		log("浏览器运行结果：\n%s", strings.TrimSpace(string(output)))
	}
	if err != nil {
		_ = os.WriteFile(filepath.Join(evidenceDir, "failure.txt"), output, 0o600)
		log("浏览器验证失败：%v", err)
		return fmt.Errorf("真实浏览器验证失败；证据保留在 %s：%w", evidenceDir, err)
	}
	select {
	case <-server.done:
		if server.exitErr != nil {
			return fmt.Errorf("浏览器验证期间服务退出：%w", server.exitErr)
		}
		return errors.New("浏览器验证期间服务意外退出")
	default:
	}
	log("结论：通过；截图、下载文件、summary.json 与 run.log 均保留在证据目录")
	return nil
}

func findRepoRoot() (string, error) {
	current, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("读取当前目录失败：%w", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(current, "go.mod")); err == nil {
			return current, nil
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", errors.New("请从 Lanparcel 源码仓库内运行此冒烟脚本")
		}
		current = parent
	}
}

func gitHead(repoRoot string) (string, error) {
	command := exec.Command("git", "rev-parse", "HEAD")
	command.Dir = repoRoot
	output, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("读取最终提交失败：%w", err)
	}
	return strings.TrimSpace(string(output)), nil
}

func startServer(binaryPath, workingDir string) (*runningServer, string, error) {
	command := exec.Command(binaryPath, "serve", "--port", "0")
	command.Dir = workingDir
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, "", fmt.Errorf("读取服务启动输出失败：%w", err)
	}
	stderr, err := command.StderrPipe()
	if err != nil {
		return nil, "", fmt.Errorf("读取服务错误输出失败：%w", err)
	}
	if err := command.Start(); err != nil {
		return nil, "", fmt.Errorf("启动隔离目录中的正式程序失败：%w", err)
	}
	lines := make(chan string, 8)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 4096), 1<<20)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
	}()
	stderrDone := make(chan []byte, 1)
	go func() {
		output, _ := io.ReadAll(stderr)
		stderrDone <- output
	}()
	server := &runningServer{command: command, done: make(chan struct{})}
	go func() {
		server.exitErr = command.Wait()
		close(server.done)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), startupTimeout)
	defer cancel()
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				<-server.done
				stderrOutput := <-stderrDone
				return nil, "", fmt.Errorf("服务未输出本机访问地址：%v；%s", server.exitErr, strings.TrimSpace(string(stderrOutput)))
			}
			if strings.HasPrefix(line, "访问地址：") {
				accessURL := strings.TrimSpace(strings.TrimPrefix(line, "访问地址："))
				parsed, err := url.Parse(accessURL)
				if err == nil && parsed.Host != "" && parsed.Query().Get("token") != "" {
					return server, accessURL, nil
				}
				server.stop()
				return nil, "", errors.New("服务启动输出中没有有效的本机访问地址")
			}
		case <-server.done:
			stderrOutput := <-stderrDone
			return nil, "", fmt.Errorf("服务在启动地址输出前退出：%v；%s", server.exitErr, strings.TrimSpace(string(stderrOutput)))
		case <-ctx.Done():
			server.stop()
			return nil, "", errors.New("等待服务启动超时")
		}
	}
}

func (server *runningServer) stop() {
	if server == nil || server.command == nil || server.command.Process == nil {
		return
	}
	select {
	case <-server.done:
		return
	default:
	}
	_ = server.command.Process.Kill()
	<-server.done
}

func redactAccessToken(output []byte, accessURL string) []byte {
	parsed, err := url.Parse(accessURL)
	if err != nil {
		return output
	}
	token := parsed.Query().Get("token")
	if token == "" {
		return output
	}
	return []byte(strings.ReplaceAll(string(output), token, "[已隐藏]"))
}

func copyFile(source, destination string) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(output, input)
	closeErr := output.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func readFile(path string) []byte {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return data
}
