# AI 对话

`server/app/util/ai` 在 Go 进程内使用 Eino ADK 调用模型工具，通过 bbolt 保存多个会话。面板的 SSH、审批、日志以及配置读取由业务层接入。

## 开始对话

```go
package conversation

import (
	"context"
	"os"

	"server/app/util/ai"
)

func firstTurn(ctx context.Context, directory, question string) (string, string, error) {
	m := ai.NewManager(directory)
	defer m.Close()

	err := m.SetConfig(ai.Config{
		BaseURL: "https://api.openai.com/v1",
		Model:   os.Getenv("AI_MODEL"),
		APIKey:  os.Getenv("AI_API_KEY"),
	})
	if err != nil {
		return "", "", err
	}
	session, err := m.Create("")
	if err != nil {
		return "", "", err
	}
	answer, err := m.Chat(ctx, session.ID, question)
	return session.ID, answer, err
}
```

设置环境变量 `AI_MODEL` 和 `AI_API_KEY` 后，调用 `firstTurn(ctx, "./data/ai", "帮我整理本周的发布记录")`。返回值依次为会话 ID、回答和错误。请保存会话 ID 供追问使用。即使首轮请求失败，已经创建的会话也可凭 ID 重试。

常驻服务可在启动时为每个索引创建一个 Manager，让所有请求复用它，在退出时调用 `Close()` 释放文件。模型连接配置只驻留内存，重启后再次调用 `SetConfig`。创建会话、改名和查阅本地历史都可以在配置模型之前执行。

## 使用 Eino 工具

对已初始化的 Manager，在 `ChatOptions.Tools` 中传入 Go 函数即可开始工具对话。例如让用户查询本程序的 Go 版本，工具只需返回 `runtime.Version()`。

```go
version := ai.AgentTool{
	Name:        "go_version",
	Description: "读取当前程序使用的 Go 版本",
	Run: func(ctx context.Context, args map[string]string) (string, error) {
		return runtime.Version(), nil
	},
}
return m.Chat(ctx, session.ID, "这个程序用的是什么版本的 Go？", ai.ChatOptions{
	Tools: []ai.Tool{version},
})
```

同一个 `session.ID` 可用于后续追问。工具由模型按需调用，Eino 把调用结果关联到对应步骤并继续生成回答。模型网关需要支持工具调用。面板助手的运行记录和 SSH 输出由业务层单独落盘。

| 使用场景 | 入口 |
| --- | --- |
| 保存会话并使用已有 Eino 工具 | 将已有的 `[]tool.BaseTool` 直接传给 `ChatOptions.Tools`。也可以用 `[]ai.Tool{version, nativeTool}` 混合使用。 |
| 业务自行管理会话、取消和工具授权 | `client.Complete(ctx, ai.Request{Messages: messages, Tools: tools})`，通过 `OnText` 接收公开正文，通过 `History` 按需恢复历史。 |
| 向工具传递会话变量或监听运行事件 | `client.RunAgent(ctx, req, adk.WithSessionValues(values), adk.WithCallbacks(handler))`。持久化对话使用 `ChatOptions.RunOptions` 传入相同选项。 |
| 自定义 Eino 中间件、检查点、运行选项和原始事件 | `client.AgentModel(ctx, modelName)` 返回原生 `model.AgenticModel`，可交给 `adk.NewTypedChatModelAgent` 和 `adk.NewTypedRunner`。留空模型名称使用连接中的默认模型。 |

需要自行消费事件时，可以直接使用 Eino 的 Runner。例如在已有的 `client` 上创建一个原生 Runner：

```go
model, err := client.AgentModel(ctx, "")
if err != nil {
	return err
}
agent, err := adk.NewTypedChatModelAgent(ctx, &adk.TypedChatModelAgentConfig[*schema.AgenticMessage]{
	Name:  "assistant",
	Model: model,
})
if err != nil {
	return err
}
runner := adk.NewTypedRunner(adk.TypedRunnerConfig[*schema.AgenticMessage]{Agent: agent})
events := runner.Query(ctx, "介绍一下你可以做什么")
for event, ok := events.Next(); ok; event, ok = events.Next() {
	if event.Err != nil {
		return event.Err
	}
	// 在这里处理 Eino 原生事件。
}
```

完整的原生配置和事件接口见 [Eino ADK](https://www.cloudwego.io/zh/docs/eino/overview/eino_adk_quickstart/)。

## 存储位置

面板使用工具包的默认索引名 `conversations.data`。

- `data/ai/conversations.data` 保存会话标题、创建和更新时间，以及业务共享数据。列出会话时只读索引。
- `data/ai/sessions/<会话 ID>.data` 保存消息、模型续接信息和业务记录。创建会话和查询新会话的历史仅使用索引；首轮问答成功，或业务通过 `ViewSessionData`、`UpdateSessionData` 访问分库时，管理器才会创建文件。面板默认会话使用 `default.data`。

管理器保留索引文件和最近使用的一个空闲会话文件。并发事务各自持有正在访问的文件，完成后会释放多余的文件映射。面板助手将已结束的工具输出落盘，打开对应会话时再读取。

独立使用工具包时，可通过第二个参数指定索引名。例如，`ai.NewManager("./data/ai", "assistant.data")` 使用 `assistant.data` 和 `assistant.data.sessions/`。同一目录中的自定义索引各自保存会话。索引名使用单个文件名，`sessions` 和以 `.sessions` 结尾的名称是保留名。

## 模型地址

`BaseURL` 填 API 前缀，客户端会在它后面追加接口路径。官方地址需包含 `/v1`，使用中转网关时填写网关实际暴露的前缀。

| `Provider` | `BaseURL` 示例 | 发送消息 | 获取模型 |
| --- | --- | --- | --- |
| `openai` 或留空 | `https://api.openai.com/v1` | `responses`，上游不支持时使用 `chat/completions` | `models` |
| `anthropic` | `https://api.anthropic.com/v1` | `messages` | `models` |

单次请求可直接用 `ai.NewClient(config).Complete(ctx, ai.Request{Messages: messages})`，其中 `messages` 为 `[]ai.Message`。可用模型由 `client.Models(ctx)` 查询。

`Manager.Chat` 和 `Client.Complete` 都会在传入工具或 Eino 运行选项时启用 ADK。若要在纯文本对话中也使用原生 Agent，可将同一个 `ai.Request` 传给 `Client.RunAgent`。

## 创建、列出和重命名会话

`m.Create(title)` 返回 `ai.Session`。其中 `ID` 用于后续操作，`Title` 用于显示，`CreatedAt` 和 `UpdatedAt` 是 Unix 毫秒时间戳。传空标题时，首次成功的 `Chat` 会用本轮提问补齐标题。

列表页调用 `m.Sessions()` 可一次读取全部摘要，按 `UpdatedAt` 从新到旧排列，同一毫秒内按 ID 升序排列。详情页和改名后的界面可调用 `m.Session(id)` 读回单个摘要。以下函数可放入前例的 `conversation` 包。

```go
func renameSession(m *ai.Manager, id, title string) (ai.Session, error) {
	if err := m.Rename(id, title); err != nil {
		return ai.Session{}, err
	}
	return m.Session(id)
}
```

`Rename` 用于显式改名，先去掉标题首尾空白，空标题返回错误，超过 80 个 Unicode 码点的标题自动截断。成功后同时更新 `UpdatedAt`。业务自行记录一轮活动时可调用 `m.Touch(id, suggestedTitle)` 更新活动时间，它只在原有标题为空时补上建议标题。两个方法都要求 ID 已存在于会话索引中。

## 重启后续聊与流式显示

旧 Manager 关闭后，使用相同的目录和索引名重新打开存储，把之前保存的 ID 交给 `Chat`。同一进程内追问可直接复用已配置的 Manager。不同会话可并发对话，同一会话在上一轮结束前再次调用 `Chat` 会收到错误。

```go
func resume(ctx context.Context, directory, id, question string, config ai.Config, render func(string)) (string, error) {
	m := ai.NewManager(directory)
	defer m.Close()
	if err := m.SetConfig(config); err != nil {
		return "", err
	}
	answer, err := m.Chat(ctx, id, question, ai.ChatOptions{OnText: render})
	if err != nil {
		return "", err
	}
	if render != nil {
		render(answer)
	}
	return answer, nil
}
```

`OnText` 的参数是到目前为止生成的完整公开正文。界面每次用它替换草稿，结束后用 `Chat` 返回的最终回答覆盖最后一次预览。调用方也可以传 `nil`，只取最终回答。

成功的一轮会在同一事务中保存问题、回答和模型续接游标。服务端支持续接时，下一轮只发送本轮消息和上一条响应 ID。如果该 ID 过期，或续接遇到通用 HTTP 400，客户端会读取近期历史重试一次。服务端返回 `store: false`、使用 Chat Completions 或 Anthropic Messages 时，靠本地历史续聊，最多读取最近 32 条消息。更改模型服务地址或协议会从当前问题开始新的模型上下文，本地历史仍可翻阅。

## 按页读取历史

`History(id, before, limit)` 按消息条数分页，一轮成功问答占两条。`limit` 取 1 到 100，`before = 0` 表示最新页。每页按时间正序返回，`entry.Role` 和 `entry.Content` 分别给出角色和正文。向前翻页时传入当前页第一条的 `Seq`，下一页只包含更早的消息。

```go
func visitHistory(m *ai.Manager, id string, visit func([]ai.Entry) error) error {
	const pageSize = 20
	var before uint64
	for {
		page, err := m.History(id, before, pageSize)
		if err != nil {
			return err
		}
		if len(page) == 0 {
			return nil
		}
		if err := visit(page); err != nil {
			return err
		}
		if len(page) < pageSize {
			return nil
		}
		before = page[0].Seq
	}
}
```

显示聊天窗口时，可将 `visit` 收到的每一页插在已显示消息的前面。新创建或已清空历史的会话返回空页，索引中不存在该 ID 时返回错误。

## 清空记录或删除会话

| 操作 | 删除的数据 | 操作后的用途 |
| --- | --- | --- |
| `m.ClearHistory(id)` | 通用 `Chat` 的消息与模型续接游标 | 已注册会话可用同一 ID 从头聊天，会话摘要和分库中的自定义业务 bucket 均保留。 |
| `m.ClearSessionData(id)` | 整个会话分库文件，包含消息、游标与业务数据 | 会话摘要仍可在列表中找到。下次访问会话数据时按需重建分库。 |
| `m.Delete(id)` | 会话索引中的该条摘要及整个分库文件 | 会话从列表中移除，再次查询该 ID 的摘要会返回错误。 |

面板助手的执行记录和审批记录存放在会话业务桶中，因此面板的“清空历史”调用 `ClearSessionData`。独立应用只需清除通用聊天记录时选用 `ClearHistory`，它只清理消息和游标这两个桶。

`ClearHistory` 对已注册的空会话可重复调用，对未注册 ID 返回错误。`ClearSessionData` 和 `Delete` 也可重复调用。若当前会话还在回复，调用方先暂停向该 ID 发送新消息，取消本轮上下文并等待 `Chat` 返回，然后执行所选操作。

下面的函数在后台发送一轮消息，将最终回答或错误交给 `finish`。界面把返回的函数绑定到该轮的“清空历史”按钮。用户点击后调用它，检查其返回的错误，再刷新历史。让 `finish` 将完成事件投递给界面并及时返回，因为清理函数会等待本轮工作结束。

```go
func startReply(parent context.Context, m *ai.Manager, id, question string, finish func(string, error)) func() error {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cancel()
		answer, err := m.Chat(ctx, id, question)
		finish(answer, err)
	}()
	return func() error {
		cancel()
		<-done
		return m.ClearHistory(id)
	}
}
```

## 扩展本轮上下文

调用方可以注册命名能力，例如让模型知道应用的发行版本。回调接收本轮的会话 ID 和提问，可根据 `ctx` 取消工作。需要它的那次请求通过 `Capabilities` 点名调用。

```go
err := m.Register("release", func(_ context.Context, _, _ string) (string, error) {
	return "当前发布版本为 " + version, nil
})
if err != nil {
	return "", err
}
return m.Chat(ctx, session.ID, "当前发布的是什么版本？", ai.ChatOptions{
	Capabilities: []string{"release"},
})
```

业务共享数据通过 `ViewData` 和 `UpdateData` 访问。会话专属数据使用 `ViewSessionData(id, fn)` 和 `UpdateSessionData(id, fn)`。回调中直接使用传入的 `tx` 完成读写，避免嵌套调用存储方法。会话管理器占用以 NUL 字节开头的 `ai/` 桶。
