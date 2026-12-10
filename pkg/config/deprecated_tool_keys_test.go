package config

import (
	"reflect"
	"testing"
)

func TestRemovedToolConfigWarnings(t *testing.T) {
	raw := []byte(`{
	  "version": 2,
	  "tools": {
	    "spawn": {"enabled": true},
	    "spawn_status": {"enabled": true},
	    "delegate": {"enabled": false},
	    "message": {"enabled": true, "media_enabled": true},
	    "todo": {"enabled": true},
	    "todo_write": {"enabled": true},
	    "list_dir": {"enabled": true},
	    "create_goal": {"enabled": true},
	    "get_goal": {"enabled": false},
	    "update_goal": {"enabled": true},
	    "job_run": {"enabled": true},
	    "job_list": {"enabled": true},
	    "job_output": {"enabled": true},
	    "job_kill": {"enabled": true},
	    "tool_search_tool_bm25": {"enabled": true},
	    "tool_search_tool_regex": {"enabled": false},
	    "dsh": {"jobs": {"enabled": false}},
	    "mcp": {"discovery": {"use_bm25": false, "use_regex": true}}
	  }
	}`)
	got := RemovedToolConfigWarnings(raw)
	want := []string{
		"tools.create_goal",
		"tools.delegate",
		"tools.dsh.jobs",
		"tools.get_goal",
		"tools.job_kill",
		"tools.job_list",
		"tools.job_output",
		"tools.job_run",
		"tools.list_dir",
		"tools.mcp.discovery.use_bm25",
		"tools.mcp.discovery.use_regex",
		"tools.message",
		"tools.spawn",
		"tools.spawn_status",
		"tools.todo",
		"tools.todo_write",
		"tools.tool_search_tool_bm25",
		"tools.tool_search_tool_regex",
		"tools.update_goal",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("warnings = %v, want %v", got, want)
	}
}

func TestLoadConfigWithRemovedToolKeysStillSucceeds(t *testing.T) {
	raw := []byte(`{
	  "version": 2,
	  "model_list": [{"model_name":"m","model":"m","provider":"openai","api_base":"http://127.0.0.1:1","api_key":"x"}],
	  "tools": {"spawn": {"enabled": false}, "job_run": {"enabled": false}, "message": {"enabled": false}},
	  "agents": {"defaults": {"workspace": ""}}
	}`)
	cfg, err := loadConfig(raw)
	if err != nil {
		t.Fatalf("loadConfig with removed tool keys must succeed, got %v", err)
	}
	if cfg.Version != CurrentVersion {
		t.Fatalf("version = %d, want %d", cfg.Version, CurrentVersion)
	}
}