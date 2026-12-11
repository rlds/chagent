package integrationtools

import (
	"context"
	"fmt"

	"github.com/rlds/chagent/pkg/taskstate"
)

// 本文件只保留 task_update{todos} 的待办参数 schema 与替换逻辑。
// 待办清单能力只由 task_update{todos} 提供。
func todosParameter() map[string]any {
	return map[string]any{
		"type":        "array",
		"description": "完整任务清单，替换此前的清单。",
		"items": map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"content": map[string]any{
					"type":        "string",
					"description": "任务是什么，一句简短命令式描述。",
				},
				"status": map[string]any{
					"type":        "string",
					"description": "pending（未开始）| in_progress（进行中）| completed（已完成）。",
					"enum":        []string{taskstate.TodoPending, taskstate.TodoInProgress, taskstate.TodoCompleted},
				},
			},
			"required": []string{"content", "status"},
		},
	}
}

// applyTodos 实现 task_update{todos} 替换整份任务清单的逻辑：先校验任务状态与阶段，再校验清单内容与并行
// in_progress 策略，最后持久化并标记进展。两个入口的行为必须保持一致。
func (t taskStateToolBase) applyTodos(ctx context.Context, toolName string, args map[string]any) *ToolResult {
	sessionKey, store, errResult := t.resolve(ctx, toolName)
	if errResult != nil {
		return errResult
	}

	state, found := loadState(store, sessionKey)
	if !found {
		return ErrorResult("错误：当前会话没有任务状态；请先调用 task_update start")
	}
	switch state.Phase {
	case taskstate.PhaseActive, taskstate.PhasePaused, taskstate.PhaseBlocked:
		// 允许
	case taskstate.PhaseComplete:
		return ErrorResult("错误：任务已完成，不能更新任务清单")
	default:
		return ErrorResult(fmt.Sprintf("错误：当前任务阶段 %s 不允许更新任务清单", state.Phase))
	}

	todos, err := getTodoArgs(args, t.opts.AllowParallelInProgress)
	if err != nil {
		return ErrorResult("错误：" + err.Error())
	}
	state.Todos = todos
	state.MarkProgress(t.opts.now())
	if persistResult := persistState(store, sessionKey, state); persistResult != nil {
		return persistResult
	}

	pending, inProgress, completed := 0, 0, 0
	for _, todo := range todos {
		switch todo.Status {
		case taskstate.TodoPending:
			pending++
		case taskstate.TodoInProgress:
			inProgress++
		case taskstate.TodoCompleted:
			completed++
		}
	}
	return NewToolResult(fmt.Sprintf(
		"任务清单已更新：%d 项待处理，%d 项进行中，%d 项已完成。",
		pending, inProgress, completed,
	))
}
