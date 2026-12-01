# AI 对话

`server/app/util/ai` 支持 OpenAI、Anthropic 和兼容网关。按使用场景选择入口。

| 场景 | 入口 |
| --- | --- |
| 单次提问、流式回复、查询模型 | [Client](#模型客户端) |
| 将多个会话保存在本地目录 | [Manager](#使用本地会话) |
| 使用业务已有的数据库和 repo | [ManagerOptions.Storage](#使用业务数据库) |
| 给模型添加工具或直接调用 Eino | [工具示例](#接入-eino-工具) |
| 让模型按需读取技能说明 | [技能目录](#注册技能) |

## 模型客户端

### OpenAI 单次问答

这个程序读取环境变量 `OPENAI_API_KEY` 和 `OPENAI_MODEL`，输出最终回复。常驻服务可以复用同一个客户端。后续代码片段沿用导入路径 `server/app/util/ai`。

```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"server/app/util/ai"
)

func main() {
	client, err := ai.NewClient(ai.Config{
		Provider: ai.OpenAI,
		BaseURL:  "https://api.openai.com/v1",
		Model:    os.Getenv("OPENAI_MODEL"),
		APIKey:   os.Getenv("OPENAI_API_KEY"),
	})
	if err != nil {
		log.Fatal(err)
	}
	reply, err := client.Chat(context.Background(), ai.Request{Prompt: "用一句话解释什么是事务。"})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(reply.Text)
}
```

`Provider` 留空时使用 OpenAI 协议。客户端优先请求 Responses，网关明确表示不支持时会切换到 Chat Completions。`BaseURL` 填 API 前缀。远程地址使用 HTTPS，本机回环地址也支持 HTTP。

### Anthropic 单次问答

直连 Anthropic 时使用 `ai.Anthropic`，客户端会请求 Messages 接口。`ANTHROPIC_MODEL` 填服务商提供的模型名。

```go
func askClaude(ctx context.Context, question string) (string, error) {
	client, err := ai.NewClient(ai.Config{
		Provider: ai.Anthropic,
		BaseURL:  "https://api.anthropic.com/v1",
		Model:    os.Getenv("ANTHROPIC_MODEL"),
		APIKey:   os.Getenv("ANTHROPIC_API_KEY"),
	})
	if err != nil {
		return "", err
	}
	reply, err := client.Chat(ctx, ai.Request{Prompt: question})
	return reply.Text, err
}
```

### 查询可选模型

只列模型时可以省略默认模型。选中后，用下一例的 `Request.Model` 指定当轮模型。

```go
func listModels(ctx context.Context, baseURL, apiKey string) ([]string, error) {
	client, err := ai.NewClient(ai.Config{BaseURL: baseURL, APIKey: apiKey})
	if err != nil {
		return nil, err
	}
	return client.Models(ctx)
}
```

### 更新模型配置

设置表单可以用 `Config.WithSettings` 校验新值，再用返回的配置创建客户端。`key` 传 `nil` 时，只在地址同源时沿用原密钥。要清空密钥，传入指向空字符串的指针。

```go
func changeModel(current ai.Config, selected string) (*ai.Client, error) {
	updated, err := current.WithSettings(current.BaseURL, selected, nil)
	if err != nil {
		return nil, err
	}
	return ai.NewClient(updated)
}
```

### 流式回复、已有消息和指定模型

`Messages` 按时间正序传入，`Prompt` 会自动追加为最后一条用户消息。`OnText` 收到的是截至当前的正文，适合直接替换界面上的草稿。下面的 `showDraft` 是调用方的界面更新函数。

```go
func streamAnswer(ctx context.Context, client *ai.Client, selected string, showDraft func(string)) (string, error) {
	reply, err := client.Chat(ctx, ai.Request{
		Model:        selected,
		Instructions: "用中文回答，每个示例限一句话。",
		Messages: []ai.Message{
			{Role: "user", Content: "事务有哪些特性？"},
			{Role: "assistant", Content: "原子性、一致性、隔离性和持久性。"},
		},
		Prompt: "举一个原子性的例子。",
		OnText: showDraft,
	})
	return reply.Text, err
}
```

### 图片输入

把图片和对应的问题放在同一条用户消息中。`MIMEType` 填图片的实际类型，`Data` 填 Base64 正文。以下示例接收一张 PNG 截图的原始字节，需要选择支持图片输入的模型。

```go
func describeScreenshot(ctx context.Context, client *ai.Client, png []byte) (string, error) {
	reply, err := client.Chat(ctx, ai.Request{
		Messages: []ai.Message{{
			Role:    "user",
			Content: "截图中显示了什么错误？",
			Images:  []ai.Image{{MIMEType: "image/png", Data: base64.StdEncoding.EncodeToString(png)}},
		}},
	})
	return reply.Text, err
}
```

示例使用标准库 `encoding/base64`。通过 `Manager.Chat` 发送时，可将含图消息放入 `ChatRequest.Context`，问题放入 `Prompt`。本地会话历史保存提问和回答，图片仅随当轮请求发送。

## 使用本地会话

### 创建、续聊和关闭

同一管理器可服务多个会话。连续调用 `Chat` 时传同一个 `session.ID` 即可。再次运行程序时，用同一目录、索引文件名和已保存的 ID 打开已有会话。

```go
func localChat(ctx context.Context, client *ai.Client, dir string) (string, string, error) {
	manager, err := ai.NewManager(ai.ManagerOptions{Directory: dir, Client: client})
	if err != nil {
		return "", "", err
	}
	defer manager.Close()

	session, err := manager.Create("")
	if err != nil {
		return "", "", err
	}
	if _, err := manager.Chat(ctx, session.ID, ai.ChatRequest{Prompt: "我的项目叫海星。"}); err != nil {
		return session.ID, "", err
	}
	answer, err := manager.Chat(ctx, session.ID, ai.ChatRequest{Prompt: "我的项目叫什么？"})
	return session.ID, answer, err
}
```

文件在首次访问时打开。默认索引为 `conversations.data`，每个会话的消息存入 `sessions/<会话 ID>.data`。同一目录需要多套独立会话时，可设置 `ai.ManagerOptions{Directory: dir, Filename: "support.data", Client: client}`，对应的消息目录为 `support.data.sessions/`。

### 切换客户端或模型

`ChatRequest.Client` 覆盖本轮客户端，`Model` 覆盖该客户端的默认模型。`Context` 随本轮发送，历史中保存用户提问和最终回答。切换服务或账户后，后续请求使用新的模型上下文。

```go
func askWithContext(ctx context.Context, manager *ai.Manager, id string, client *ai.Client, model string) (string, error) {
	return manager.Chat(ctx, id, ai.ChatRequest{
		Client:       client,
		Model:        model,
		Instructions: "只根据本轮提供的资料回答。",
		Context:      []ai.Message{{Role: "user", Content: "发布记录：本次发布版本为 2.1。"}},
		Prompt:       "这次发布的版本是多少？",
	})
}
```

### 列表、详情与重命名

会话按最近更新时间倒序分页。第一页传空字符串，后续将返回的 `NextCursor` 原样传回，每页可取 1 到 100 个。用 `Rename` 更新标题，用 `Session` 读取该条摘要。

```go
func listSessions(manager *ai.Manager) error {
	var cursor string
	for {
		page, err := manager.Sessions(cursor, 20)
		if err != nil {
			return err
		}
		for _, session := range page.List {
			fmt.Println(session.ID, session.Title, time.UnixMilli(session.UpdatedAt))
		}
		if page.NextCursor == "" {
			return nil
		}
		cursor = page.NextCursor
	}
}

func renameSession(manager *ai.Manager, id string) (ai.Session, error) {
	if err := manager.Rename(id, "发布记录"); err != nil {
		return ai.Session{}, err
	}
	return manager.Session(id)
}
```

### 历史翻页

首次查询传 `before=0`，从最近的消息开始读取。每页容量为 1 到 100，每页内的消息按时间正序排列。向前翻页时传上一页的 `NextCursor`，其值为 0 时已经读完。

```go
func showHistory(manager *ai.Manager, id string) error {
	var before uint64
	for {
		page, err := manager.History(id, before, 20)
		if err != nil {
			return err
		}
		for _, entry := range page.List {
			fmt.Println(entry.Role, entry.Content)
		}
		if page.NextCursor == 0 {
			return nil
		}
		before = page.NextCursor
	}
}
```

### 清空历史与删除会话

“清空历史”保留会话及标题。“删除会话”同时清理摘要和消息。同一会话正在回复时，这两个操作会返回错误。需要中止时，先取消传给 `Chat` 的上下文并等待它返回。

```go
func clearMessages(manager *ai.Manager, id string) error {
	return manager.ClearHistory(id)
}

func deleteConversation(manager *ai.Manager, id string) error {
	return manager.Delete(id)
}
```

## 使用业务数据库

已有会话 ID 的业务只需在 `NewManager` 时通过 `Storage` 绑定 repo 的 `Load` 和 `Save`。此后直接调用 `manager.Chat(ctx, id, request)`。省略 `Storage` 并传入 `Directory` 时，管理器使用本地文件。

### 在服务初始化时绑定 repo

这个 SQLite 示例使用 `context`、`database/sql`、`errors` 和 `server/app/util/ai`。调用者传入已经打开的数据库和创建好的模型客户端，将返回的管理器保存在服务中，服务停止时调用 `manager.Close()`。

```go
type chatRepo struct {
	db           *sql.DB
	connectionID string
}

func openChats(db *sql.DB, client *ai.Client, connectionID string) (*ai.Manager, error) {
	repo := chatRepo{db: db, connectionID: connectionID}
	return ai.NewManager(ai.ManagerOptions{
		Client: client,
		Storage: &ai.Storage{
			Load: repo.load,
			Save: repo.save,
		},
	})
}

func ask(ctx context.Context, manager *ai.Manager, sessionID, question string) (string, error) {
	return manager.Chat(ctx, sessionID, ai.ChatRequest{Prompt: question})
}
```

示例用 `(session_id, connection_id)` 限定同一会话可用的模型上下文。这里每个管理器绑定一个固定的模型连接，服务地址、模型或账户变化时使用新的 `connectionID`。下面两段 repo 方法都使用这张示例表。

```sql
CREATE TABLE example_chat_turns (
    id            INTEGER PRIMARY KEY,
    session_id    TEXT NOT NULL,
    connection_id TEXT NOT NULL,
    prompt        TEXT NOT NULL,
    answer        TEXT NOT NULL,
    response_id   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX example_chat_turns_history ON example_chat_turns (session_id, connection_id, id);
```

### 读取续接状态与历史

`Load` 先取最近一轮的响应 ID。上游需要历史时，`LoadHistory` 才查询最近 16 轮，按时间正序展开成模型可读的消息。`OnExpired` 只清除这次读取的旧值。

```go
func (r chatRepo) load(ctx context.Context, sessionID string) (ai.Memory, error) {
	var id int64
	var previousID string
	err := r.db.QueryRowContext(ctx, `
		SELECT id, response_id FROM example_chat_turns
		WHERE session_id = ? AND connection_id = ? ORDER BY id DESC LIMIT 1`,
		sessionID, r.connectionID).Scan(&id, &previousID)
	if errors.Is(err, sql.ErrNoRows) {
		return ai.Memory{}, nil
	}
	if err != nil {
		return ai.Memory{}, err
	}
	return ai.Memory{
		ResponseID: previousID,
		LoadHistory: func(ctx context.Context) ([]ai.Message, error) {
			rows, err := r.db.QueryContext(ctx, `
				SELECT prompt, answer FROM (
					SELECT id, prompt, answer FROM example_chat_turns
					WHERE session_id = ? AND connection_id = ? AND id <= ?
					ORDER BY id DESC LIMIT 16
				) AS recent ORDER BY id`, sessionID, r.connectionID, id)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			var messages []ai.Message
			for rows.Next() {
				var prompt, answer string
				if err := rows.Scan(&prompt, &answer); err != nil {
					return nil, err
				}
				messages = append(messages, ai.Message{Role: "user", Content: prompt},
					ai.Message{Role: "assistant", Content: answer})
			}
			return messages, rows.Err()
		},
		OnExpired: func(ctx context.Context) error {
			_, err := r.db.ExecContext(ctx, `
				UPDATE example_chat_turns SET response_id = ''
				WHERE id = ? AND response_id = ?`, id, previousID)
			return err
		},
	}, nil
}
```

### 保存成功回复

模型成功回复后，管理器调用 `Save`。示例用一次写入同时保存提问、最终正文和可续接的响应 ID。保存失败时，`Chat` 同时返回已生成的正文和保存错误，调用方仍可展示这次回答。

```go
func (r chatRepo) save(ctx context.Context, sessionID, prompt string, reply ai.Response) error {
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO example_chat_turns (session_id, connection_id, prompt, answer, response_id)
		VALUES (?, ?, ?, ?, ?)`, sessionID, r.connectionID, prompt, reply.Text, reply.ResponseID)
	return err
}
```

### 复用现有的会话管理方法

如果业务已经有会话管理接口，可以直接沿用这些接口。若希望通过 `manager.Sessions` 等统一入口调用，将需要的回调在同一次初始化中赋给 `Storage`。管理器调用未配置的操作时会返回错误。

| `ai.Storage` 回调签名 | 绑定后调用示例 | repo 负责的数据 |
| --- | --- | --- |
| `Create(title string) (ai.Session, error)` | `manager.Create("发布记录")` | 新会话的 ID、标题和创建时间 |
| `Sessions(cursor string, limit int) (ai.Page[ai.Session, string], error)` | `manager.Sessions("", 20)` | 按最近更新时间倒序取一页，同一时间以 ID 排序 |
| `Session(id string) (ai.Session, error)` | `manager.Session(id)` | 指定 ID 的会话摘要 |
| `Rename(id, title string) error` | `manager.Rename(id, "发布说明")` | 会话标题和更新时间 |
| `History(id string, before uint64, limit int) (ai.Page[ai.Entry, uint64], error)` | `manager.History(id, 0, 20)` | 当前会话中早于游标的一页消息，页内按序号升序 |
| `ClearHistory(id string) error` | `manager.ClearHistory(id)` | 清除该会话的消息和模型续接状态，保留摘要 |
| `Delete(id string) error` | `manager.Delete(id)` | 在同一事务内删除会话及其关联消息 |

例如业务 repo 的列表方法符合上表签名，就可以在创建管理器时写 `Sessions: repo.ListSessions`。首次请求的 `cursor` 为空字符串，`before` 为零。repo 返回的 `Page.NextCursor` 指向下一页，为零值时已读完。分页 SQL 可多取一条判断是否还有下一页。页面展示历史使用 `History`，模型续聊按需读取上下文使用 `Load` 返回的 `Memory.LoadHistory`。

### 面板的数据库与分页接口

面板使用自增整数标识会话与对话。模型返回的续接标识单独保存在 `cloud_ai_chats.response_id`。首次打开时可以调用 `/ai/session/info` 获取最近的会话，首次使用面板会自动创建一个。后续请求传入返回的数字 `id`。

`/ai/session/info` 的 `data` 示例

```json
{
  "id": 1,
  "title": "检查磁盘空间",
  "create_time": "2026-12-01 10:20:00",
  "update_time": "2026-12-01 10:25:00",
  "config": {"model_id": 0, "mode": "ask"},
  "model": {"id": 3, "name": "运维模型"},
  "ssh": {"target": "root@localhost:22"},
  "chat": {"id": 12, "status": "success"}
}
```

`config.model_id` 为 0 时自动选择首个可用模型，`model` 返回实际选择，没有模型时为 `null`。SSH 配置异常时详情写在 `ssh.error`。新会话的 `chat` 为 `null`。读取一轮完整对话使用 `/ai/chat/info`，参数为 `session_id` 和该轮的 `id`。订阅 `/ai/chat/stream` 后，首帧和状态切换帧通过 `chat` 返回完整对话，连续输出通过增量帧返回。

| 面板接口 | 首次请求示例 | 下一页参数 |
| --- | --- | --- |
| `/ai/session/list` | `{"page":0,"page_size":20,"title":"部署"}` | 将 `next_cursor_id` 和 `next_cursor_last_id` 分别传为 `cursor_id` 和 `cursor_last_id`，沿用相同搜索词 |
| `/ai/chat/history` | `{"session_id":1,"page_size":20}` | 将 `next_cursor_id` 传为 `cursor_id`，读取该会话更早的对话 |

当响应中的 `has_more` 为 `false` 时结束翻页。

模型和技能列表支持单字段筛选，也可以传 `keyword` 搜索多个字段。

| 接口 | 可单独筛选的字段 | `keyword` 匹配任一字段 |
| --- | --- | --- |
| `/ai/model/list` | `name`、`provider`、`base_url`、`model`、创建时间、更新时间 | `name`、`provider`、`base_url`、`model` |
| `/ai/skill/list` | `name`、`description`、`content`、`status`、创建时间、更新时间 | `name`、`description`、`content` |

多个条件同时传入时取交集。例如 `{"keyword":"备份","status":0}` 会返回名称、说明或正文包含“备份”的已启用技能。时间筛选使用 `create_time_start`、`create_time_end`、`update_time_start`、`update_time_end`，格式为 `YYYY-MM-DD HH:mm:ss`，可单独指定起点或终点，边界包含在结果中。

## 接入 Eino 工具

以下示例使用 `github.com/cloudwego/eino/adk`、`github.com/cloudwego/eino/callbacks` 和 `github.com/cloudwego/eino/schema`。

### 定义工具并在本地试跑

这个工具从应用启动时传入的版本号读取数据。`Parameters` 的键是必填字符串参数，值是给模型看的参数说明。`Info` 返回工具定义，`InvokableRun` 校验 JSON 参数后调用 `Run`，可以在连接模型前验证实际输出。

```go
func versionTool(version string) ai.AgentTool {
	return ai.AgentTool{
		Name:        "app_version",
		Description: "查询已安装的面板版本",
		Parameters:  map[string]string{"component": "组件名称，面板填 panel"},
		Run: func(ctx context.Context, args map[string]string) (string, error) {
			if args["component"] != "panel" {
				return "", fmt.Errorf("未知组件 %q", args["component"])
			}
			return version, nil
		},
	}
}

func tryVersionTool(ctx context.Context) (string, error) {
	t := versionTool("1.2.3")
	info, err := t.Info(ctx)
	if err != nil {
		return "", err
	}
	value, err := t.InvokableRun(ctx, `{"component":"panel"}`)
	if err != nil {
		return "", err
	}
	return info.Name + " = " + value, nil // app_version = 1.2.3
}
```

### 在对话中调用工具

把工具放进 `Tools` 即可启用 Eino ADK。它也接受实现 Eino `tool.BaseTool` 的已有工具。本地会话用 `ChatRequest.Tools` 传入同一份工具列表。

```go
func askVersion(ctx context.Context, client *ai.Client, version string) (ai.Response, error) {
	return client.Chat(ctx, ai.Request{
		Prompt: "请查询面板当前安装的版本号。",
		Tools:  []ai.Tool{versionTool(version)},
	})
}
```

### 结构化参数与流式工具

`NewTool` 根据 Go 类型生成工具参数，自动解析 JSON 并把返回值交给模型。下例中业务方法直接接收整数。调用方也可以单独使用工具的 `Info`、`InvokableRun` 测试定义和执行结果。

```go
type releaseQuery struct {
	Limit int `json:"limit" jsonschema:"description=返回版本数"`
}

func releaseManager(client *ai.Client, directory string) (*ai.Manager, error) {
	t, err := ai.NewTool("list_releases", "列出最近的版本", func(ctx context.Context, q releaseQuery) ([]string, error) {
		if q.Limit < 1 {
			return nil, errors.New("返回版本数须为正数")
		}
		versions := []string{"2.1", "2.0", "1.9"}
		return versions[:min(len(versions), q.Limit)], nil
	})
	if err != nil {
		return nil, err
	}
	return ai.NewManager(ai.ManagerOptions{Client: client, Directory: directory, Tools: []ai.Tool{t}})
}
```

`ManagerOptions.Tools` 在每一轮可用，`ChatRequest.Tools` 可追加仅供本轮使用的工具。名称必须唯一。`NewStreamTool` 接收返回 Eino 流的函数，独立调用时关闭 reader 即可释放资源。

```go
func firstReleaseNote(ctx context.Context) (string, error) {
	t, err := ai.NewStreamTool("release_notes", "分段读取发布说明", func(ctx context.Context, q releaseQuery) (*schema.StreamReader[string], error) {
		notes := []string{"新增版本筛选", "支持查询历史"}
		return schema.StreamReaderFromArray(notes[:max(0, min(len(notes), q.Limit))]), nil
	})
	if err != nil {
		return "", err
	}
	reader, err := t.StreamableRun(ctx, `{"limit":2}`)
	if err != nil {
		return "", err
	}
	defer reader.Close()
	return reader.Recv()
}
```

### 注册技能

`ManagerOptions.Skills` 接受 Eino 的 `skill.Backend`。它通过 `List` 提供名称和用途，模型选择技能后通过 `Get` 取回正文。`skill` 是注册技能后占用的工具名。业务可以将这两个方法接到自己的数据库，也可以用 Eino 读取已有文件系统中的 `skills/<名称>/SKILL.md`。

例如 `skills/release-notes/SKILL.md` 可以写成：

```markdown
---
name: release-notes
description: 根据版本变动撰写用户可读的发布说明
---
按版本号从新到旧排列，每个版本用一句话说明对用户的影响。
```

下面的 `filesystem` 和 `skill` 分别来自 `github.com/cloudwego/eino/adk/filesystem` 和 `github.com/cloudwego/eino/adk/middlewares/skill`。这里为管理器设置默认技能目录。调用 `manager.Chat` 时可用 `ai.ChatRequest{Skills: backend, Prompt: question}` 为本轮指定目录。也可以在一次独立请求中设置 `ai.Request{Skills: backend, Prompt: question}`。

```go
func releaseAssistant(ctx context.Context, client *ai.Client, directory string, files filesystem.Backend) (*ai.Manager, error) {
	backend, err := skill.NewBackendFromFilesystem(ctx, &skill.BackendFromFilesystemConfig{
		Backend: files,
		BaseDir: "/skills",
	})
	if err != nil {
		return nil, err
	}
	return ai.NewManager(ai.ManagerOptions{
		Client:    client,
		Directory: directory,
		Skills:    backend,
	})
}
```

### 传入 Eino 运行选项

`RunOptions` 传给 Eino Runner。下例指定回调处理器，使业务可以接收运行事件。仅需要走 ADK 时，可以单独设置 `UseAgent: true`。传入工具或运行选项也会自动启用 ADK。

```go
func askWithEvents(ctx context.Context, client *ai.Client, handler callbacks.Handler) (ai.Response, error) {
	req := ai.Request{Prompt: "用一句话介绍面板的作用。", UseAgent: true}
	if handler != nil {
		req.RunOptions = []adk.AgentRunOption{adk.WithCallbacks(handler)}
	}
	return client.Chat(ctx, req)
}
```

### 直接使用原生模型

`AgentModel` 返回 Eino 的 `model.AgenticModel`。模型名传空字符串使用客户端配置中的默认值。下例直接调用 `Generate`，调用方也可以把返回的模型传给自己的 Eino Agent 或 Graph。

```go
func askNative(ctx context.Context, client *ai.Client, question string) (*schema.AgenticMessage, error) {
	model, err := client.AgentModel(ctx, "")
	if err != nil {
		return nil, err
	}
	return model.Generate(ctx, []*schema.AgenticMessage{schema.UserAgenticMessage(question)})
}
```
