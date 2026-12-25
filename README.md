# Agent Ensemble

一个组长带三个组员（研究员、工程师、验证员）修 Git 仓库里的 bug。智能体运行在 Claude Managed Agents（beta）上，这个仓库存放角色设定和 Go 客户端。

目前完成的是第 1 步：命令行。页面还没有做。

## 准备（只做一次）

1. 安装 Anthropic 的 `ant` 命令行工具，1.40.0 或更新版本：

   ```sh
   curl -fsSL https://platform.claude.com/install/ant.sh | sh
   ```

2. 登录。需要 Claude Console 账号和 API 额度：

   ```sh
   ant auth login   # or set ANTHROPIC_API_KEY, ant CLI: https://platform.claude.com/docs/en/cli-sdks-libraries/cli/quickstart
   ```

3. 在项目根目录创建智能体和运行环境，确认计划后输入 `y`：

   ```sh
   ant apply agents/lead.md environments/cloud.yaml
   ```

   这一步会写出 `claude-lock.json`，请提交到 Git。以后改了角色设定，再运行一次 `ant apply`。

4. 在 GitHub 建一个 fine-grained token，只给目标仓库 `Contents: Read` 权限，然后设为环境变量 `GITHUB_TOKEN`。只读就够，因为结果是补丁文件，不会推送到仓库。

## 使用

```sh
go build -C server -o bin/ensemble ./cmd/cli
./server/bin/ensemble -repo https://github.com/you/project -budget 5 "登录时邮箱含大写字母会失败，请修复"
```

- 遇到系统拿不准的操作会停下来问你，只有输入 `y` 才批准。
- 按一次 `Ctrl-C` 停止任务，再按一次退出程序。
- 补丁保存在 `runs/<会话 ID>/`。检查后在目标仓库里用 `git apply` 应用。
- `-budget` 按标价计算。已经发出的请求会跑完，所以实际花费可能略超上限。

全部参数见 `./server/bin/ensemble -h`。

## 权限

- 每次工具调用由服务端判断：放行、拒绝或请你批准（`auto` 策略）。要改成每次都问，把 `agents/*.md` 里的 `auto` 改为 `always_ask`。
- 研究员和验证员没有编辑工具，但有 `bash`，所以“不改源码”靠提示词约束，不是硬性限制。
- 沙箱只能访问软件包源和挂载的仓库。
- 会话记录保存在 Anthropic，直到你删除。

## 测试

```sh
go test -C server -race ./...
```

测试使用模拟服务器，不花钱，也不验证智能体的实际效果。
