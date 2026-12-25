// Command cli gives a bug-fixing task to the agent team and follows it in the
// terminal.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"agent-ensemble/server/internal/ensemble"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "错误：", err)
		os.Exit(1)
	}
}

func run() error {
	repo := flag.String("repo", "", "GitHub 仓库地址，例如 https://github.com/you/project")
	branch := flag.String("branch", "", "分支（默认用仓库的默认分支）")
	budget := flag.Float64("budget", 5, "整个会话的花费上限，美元")
	lockFile := flag.String("lock", "claude-lock.json", "ant apply 写出的文件")
	outDir := flag.String("out", "runs", "结果保存目录")
	flag.Parse()
	task := strings.TrimSpace(strings.Join(flag.Args(), " "))

	cfg := ensemble.Config{
		GitHubToken: os.Getenv("GITHUB_TOKEN"),
		RepoURL:     *repo,
		Branch:      *branch,
		BudgetCents: int64(math.Round(*budget * 100)),
		Title:       "Bug fix",
	}
	var missing []string
	for _, field := range []struct{ name, value string }{
		{"环境变量 GITHUB_TOKEN", cfg.GitHubToken},
		{"参数 -repo", cfg.RepoURL},
		{"任务描述（写在所有参数后面）", task},
	} {
		if field.value == "" {
			missing = append(missing, field.name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("缺少 %s。用法见 README.md", strings.Join(missing, "、"))
	}
	if cfg.BudgetCents < 1 {
		return errors.New("-budget 至少为 0.01")
	}

	var err error
	if cfg.AgentID, cfg.EnvironmentID, err = readLock(*lockFile); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ui := newConsole(os.Stdin, os.Stdout)
	session, err := ensemble.Start(ctx, anthropic.NewClient(), ui, cfg)
	if err != nil {
		return err
	}
	ui.printf("会话 %s，花费上限 $%.2f。按一次 Ctrl-C 停止任务，再按一次退出程序。", session.ID, *budget)
	go stopOnSignal(ctx, cancel, session, ui)

	message := fmt.Sprintf("The repository is at %s.\n\nTask from the user:\n%s", ensemble.RepoPath, task)
	for {
		result, err := session.RunTurn(ctx, message)
		if err != nil {
			return fmt.Errorf("%w（会话 %s 可能还在运行，请到 Claude Console 查看）", err, session.ID)
		}
		paths, err := session.SaveOutputs(ctx, filepath.Join(*outDir, session.ID), 10*time.Second)
		if err != nil {
			ui.printf("! 保存结果失败：%v", err)
		}
		for _, path := range paths {
			ui.printf("已保存：%s", path)
		}
		if result.Refused {
			ui.printf("! 模型拒绝了这次请求。")
		}
		switch result.StopReason {
		case "end_turn":
		case "budget_reached":
			return errors.New("已达到花费上限，任务暂停，结果可能不完整")
		default:
			return fmt.Errorf("任务没有正常结束：%s", result.StopReason)
		}

		message, err = ui.ask(ctx, "\n继续对组长说（直接回车结束）：")
		if errors.Is(err, errInputClosed) || (err == nil && strings.TrimSpace(message) == "") {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// stopOnSignal interrupts the agents on the first Ctrl-C and ends the program
// on the second.
func stopOnSignal(ctx context.Context, cancel context.CancelFunc, session *ensemble.Session, ui *console) {
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt)
	defer signal.Stop(signals)
	select {
	case <-ctx.Done():
		return
	case <-signals:
	}
	ui.printf("\n正在停止……")
	go func() {
		if err := session.Interrupt(ctx); err != nil && ctx.Err() == nil {
			ui.printf("! 停止失败：%v", err)
		}
	}()
	select {
	case <-ctx.Done():
	case <-signals:
		cancel()
	}
}
