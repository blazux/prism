package agent

import (
	"prism/internal/ollama"
)

var ToolDefinitions = []ollama.Tool{
	{Type: "function", Function: ollama.ToolFunction{
		Name: "resources", Description: "Workspace resource maintenance. list returns this dashboard's resources and dependencies, with exact IDs and consumers; widget narrows it, all=true includes the environment. Follow next_offset with offset for more pages; counts include references omitted from compact samples. link(widget, ids) replaces dedicated backend declarations. IDs: tool:name, cron:name, service:name, file:data/path. Prefer resources on widget add/update. For ordinary widget removal, widget action=remove already checks usage and reports cleanup: no global inventory is needed. cleanup previews by default; dry_run=false only for user-requested cleanup. Shared/protected resources stay; data/legacy need explicit selection. Creation provenance is not proof of exclusive usage.",
		Parameters: ollama.ToolParameters{Type: "object", Properties: map[string]ollama.ToolProperty{
			"action":  {Type: "string", Enum: []string{"list", "link", "cleanup"}},
			"widget":  {Type: "string", Description: "Existing widget ID on this dashboard. Required for link; optional for list and cleanup."},
			"all":     {Type: "boolean", Description: "list only: true includes all accessible workspaces and legacy resources. Default false lists this dashboard and its dependencies."},
			"offset":  {Type: "integer", Description: "list only: use next_offset returned by the preceding page to continue (default 0)."},
			"ids":     {Type: "array", Items: &ollama.ToolProperty{Type: "string"}, Description: "Exact resource IDs returned by list. For link: resources dedicated to this widget. For cleanup: explicitly selected additional resources."},
			"dry_run": {Type: "boolean", Description: "cleanup only: true previews (default), false applies the freshly checked plan."},
		}, Required: []string{"action"}},
	}},
	{Type: "function", Function: ollama.ToolFunction{
		Name: "subagent", Description: "Delegate a bounded independent task within the user's request. spawn takes task and optional context; returns id. status lists your children; wait(id) waits for a result; cancel(id) stops one. Children share your workspace, permissions, model-call budget and lifetime; no recursive delegation. Use distinct files to avoid conflicting edits. Delegate substantial independent work, not simple lookups. Wait for useful results and integrate them before finishing; unfinished children are cancelled when you stop. Children report missing user input to you.",
		Parameters: ollama.ToolParameters{Type: "object", Properties: map[string]ollama.ToolProperty{
			"action":  {Type: "string", Enum: []string{"spawn", "status", "wait", "cancel"}},
			"task":    {Type: "string", Description: "Bounded mission and expected deliverable."},
			"context": {Type: "string", Description: "Only relevant facts, constraints and file paths. Never secret values."},
			"id":      {Type: "string", Description: "Child id returned by spawn."},
		}, Required: []string{"action"}},
	}},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "docker_run",
			Description: "Start a Docker service container. A port is auto-allocated on the configured Docker backend. Use the widget and script URLs returned by this tool (they depend on the deployment). For a requested user interface, also integrate it into a dashboard widget unless the user asked for a separate app. Prefer a Docker image over installing a service into the workspace.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"image":       {Type: "string", Description: "Docker image to run (e.g. 'jgraph/drawio')"},
					"name":        {Type: "string", Description: "Short service name, letters/digits/hyphens only (e.g. 'drawio'). Container will be named prism-svc-<name>."},
					"port":        {Type: "integer", Description: "Primary port the service listens on inside the container (e.g. 3000 for the UI)"},
					"extra_ports": {Type: "array", Description: "Additional internal ports to expose (e.g. [9090, 8080] for metrics or API). Each gets its own auto-allocated published port."},
					"env":         {Type: "object", Description: "Optional environment variables as key/value pairs"},
					"command":     {Type: "string", Description: "Optional command to override the image's default entrypoint (e.g. 'tail -f /dev/null' to keep a CLI image alive, or 'nginx -g daemon off;'). Leave empty to use the image default."},
					"volumes":     {Type: "array", Description: "Ignored — the workspace (/workspace) is automatically available inside every service container via --volumes-from."},
					"gpu":         {Type: "boolean", Description: "Set to true to give the container access to all GPUs (requires nvidia-container-toolkit on the host)"},
					"purpose":     {Type: "string", Description: "One short line: what this service is for and when to use it. Always set it — it's shown back to you in your running-services index so you (later) know what you deployed instead of guessing. E.g. 'Uptime Kuma — status monitoring for the user's self-hosted services'."},
				},
				Required: []string{"image", "name", "port"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "docker_manage",
			Description: "Manage Docker containers. Actions: ps (list Prism service containers), list (all containers on the host), logs (recent logs from a service), exec (run a shell command inside a service container), stop (stop and remove a service started with docker_run).",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"action":  {Type: "string", Description: "One of: ps, list, logs, exec, stop", Enum: []string{"ps", "list", "logs", "exec", "stop"}},
					"name":    {Type: "string", Description: "Service name as given to docker_run (required for logs, exec, stop)"},
					"command": {Type: "string", Description: "Shell command to run inside the container (exec action only)"},
					"tail":    {Type: "integer", Description: "Number of log lines to return (logs action, default 50)"},
				},
				Required: []string{"action"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "docker_compose",
			Description: "Manage multi-container applications with Docker Compose. Write the docker-compose.yml to workspace first with write_file or wget, then call this tool. Container names are automatically prefixed prism-svc-<dir>-<service>-1.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"action":  {Type: "string", Description: "Action: up (start all services), down (stop and remove), ps (list services), logs (get logs), restart, exec (run a command inside a service container)", Enum: []string{"up", "down", "ps", "logs", "restart", "exec"}},
					"file":    {Type: "string", Description: "Path to docker-compose.yml relative to /workspace (e.g. 'greenbone/docker-compose.yml')"},
					"project": {Type: "string", Description: "Optional project name override. If omitted, auto-set to prism-svc-<directory> (e.g. 'prism-svc-greenbone')."},
					"service": {Type: "string", Description: "Service name to target for logs, restart, or exec"},
					"command": {Type: "string", Description: "Shell command to run inside the service container (exec action only)"},
					"tail":    {Type: "integer", Description: "Number of log lines per service (default: 50, for logs action)"},
				},
				Required: []string{"action", "file"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "exec_command",
			Description: "Execute a shell command in the workspace container. Use this to run code, compile, test, manage files, etc. Note: the Docker CLI is NOT available here — use docker_run/docker_manage/docker_compose to manage containers.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"command": {Type: "string", Description: "The bash command to execute"},
				},
				Required: []string{"command"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "wget",
			Description: "Download a file from a URL straight to the workspace (streamed to disk — no transcription, no truncation). Always use this instead of http_request + write_file to save a remote file as-is.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"url":  {Type: "string", Description: "HTTP or HTTPS URL to download from"},
					"path": {Type: "string", Description: "Destination path relative to /workspace (e.g. 'greenbone/docker-compose.yml')"},
				},
				Required: []string{"url", "path"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "edit_file",
			Description: "Edit a UTF-8 text file in the workspace by replacing exact text. Read the file first. By default old_text must match exactly once; use replace_all=true only when every occurrence should change. An empty new_text deletes the matched text. Shipped Prism tools cannot be edited.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"path":        {Type: "string", Description: "File path relative to /workspace"},
					"old_text":    {Type: "string", Description: "Exact UTF-8 text to replace; read the current file first"},
					"new_text":    {Type: "string", Description: "Replacement text; empty deletes the matched text"},
					"replace_all": {Type: "boolean", Description: "Replace every occurrence instead of requiring exactly one match (default false)"},
				},
				Required: []string{"path", "old_text", "new_text"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "write_file",
			Description: "Write content to a file in the workspace. Path is relative to /workspace.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"path":    {Type: "string", Description: "File path relative to /workspace (e.g. main.py)"},
					"content": {Type: "string", Description: "File content to write"},
				},
				Required: []string{"path", "content"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "read_file",
			Description: "Read the content of a file in the workspace.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"path": {Type: "string", Description: "File path relative to /workspace"},
				},
				Required: []string{"path"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "workspace_history",
			Description: "List recent versioned changes to the workspace. Every agent turn is auto-committed to git, so this is the undo history — use it to find a point to roll back to when a file was clobbered or a change went wrong.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"limit": {Type: "integer", Description: "How many recent changes to list (default 20, max 50)."},
				},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "workspace_restore",
			Description: "Roll one file back to how it was at a past commit (a hash from workspace_history) and record the restoration. Restores only the given path, and is itself reversible — nothing is lost.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"commit": {Type: "string", Description: "Commit hash from workspace_history."},
					"path":   {Type: "string", Description: "Workspace-relative path of the file to restore."},
				},
				Required: []string{"commit", "path"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "prism_help",
			Description: "Prism's own user documentation plus what is currently configured for this user. Call it FIRST whenever the user asks how to use or configure Prism, what you can do, where a setting lives, or whether something (email, calendar, notes vault, Telegram, Slack, Webex, MCP, knowledge base) is connected. Without a topic: the list of topics AND the current configuration. With a topic (a name from that list): the full page. Then guide the user step by step from their actual situation.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"topic": {Type: "string", Description: "A topic name from the index (e.g. 'settings-agent', 'connect-telegram'). Omit for the index + current configuration."},
				},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "agent_settings",
			Description: "Read or change the user's own agent settings (Settings → Agent): name, personality (the default one, every workspace), max_iterations per turn, thinking (extended reasoning on/off), prompt_profile (guided, standard or minimal) and reasoning_effort. Use it when the user asks to rename you, raise the turn budget after an 'iteration limit reached', turn reasoning off for speed, or pick a reasoning effort. AI configuration: Settings → AI provider in single-user, Admin → AI provider (global admin only) in multi-user. Use ai_get to see all sources. ai_source_set adds/updates a source_id; ai_source_remove deletes it; ai_source_default picks its default model; ai_source_models and ai_source_test inspect one source. ai_model_get/ai_model_set inspect/configure one source_id + model without changing the default (context_window, max_output_tokens, model_vision). Legacy ai_set edits the default without removing other sources. ai_embedding_models/ai_embedding_test inspect embeddings; ai_reset restores server defaults. Embedding changes apply automatically; ai_get reports progress; set reindex=true only after the user agrees to rebuilding their document index and sending indexed text to the selected provider. Pass a stored key_secret NAME, never a raw API key; ask for keys with request_secret or direct the user to the secure settings form. ai_test makes a short potentially billable request. Changes apply from the next message. A group's shared agent is configured by a group admin in the admin console instead.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"action":                      {Type: "string", Description: "get/set: agent behavior; ai_*: deployment AI connection", Enum: []string{"get", "set", "ai_get", "ai_set", "ai_test", "ai_models", "ai_reset", "ai_embedding_models", "ai_embedding_test", "ai_source_set", "ai_source_remove", "ai_source_default", "ai_source_models", "ai_source_test", "ai_model_get", "ai_model_set"}},
					"source_id":                   {Type: "string", Description: "Source ID from ai_get, or a new short ID for ai_source_set"},
					"context_window":              {Type: "integer", Description: "ai_model_set: effective model context in tokens (4096–2000000); 0 restores Automatic. Omit to retain."},
					"max_output_tokens":           {Type: "integer", Description: "ai_model_set: generation limit including reasoning, reply and tool arguments (1–2000000); 0 restores 16384. Bounded to a quarter of the known context. Omit to retain."},
					"model_vision":                {Type: "string", Description: "ai_model_set: image support for this model; omit to retain.", Enum: []string{"auto", "yes", "no"}},
					"source_name":                 {Type: "string", Description: "Display name for an AI source"},
					"make_default":                {Type: "boolean", Description: "Make this source and its model the conversation default"},
					"embedding_source_id":         {Type: "string", Description: "Reuse an existing source for embeddings when use_same_provider=false; empty selects a dedicated connection"},
					"provider":                    {Type: "string", Description: "AI connection provider", Enum: []string{"openai", "anthropic", "ollama", "other"}},
					"base_url":                    {Type: "string", Description: "AI server URL; defaults to official provider, custom servers require admin"},
					"model":                       {Type: "string", Description: "AI model ID"},
					"embedding_use_same_provider": {Type: "boolean", Description: "Reuse conversation connection for embeddings"},
					"embedding_provider":          {Type: "string", Enum: []string{"openai", "ollama", "other"}, Description: "Separate embedding provider"},
					"embedding_base_url":          {Type: "string", Description: "Separate embedding URL; OpenAI-compatible URLs include /v1"},
					"embedding_model":             {Type: "string", Description: "Embedding model ID; empty disables document search"},
					"embedding_key_secret":        {Type: "string", Description: "Stored credential name for a separate embedding provider"},
					"chat_vision":                 {Type: "boolean", Description: "Whether the conversation model accepts images"},
					"reindex":                     {Type: "boolean", Description: "Explicit user agreement to rebuild index when saved; required when changing embedding model/provider or resetting to different defaults"},
					"key_secret":                  {Type: "string", Description: "Name of your stored personal credential, never the API key itself"},
					"name":                        {Type: "string", Description: "set: the agent's display name (empty = default)"},
					"max_iterations":              {Type: "integer", Description: "set: model calls allowed per turn (10–500; 0 = default 75)"},
					"thinking":                    {Type: "boolean", Description: "set: extended reasoning on/off"},
					"prompt_profile":              {Type: "string", Description: "Prompt detail: guided for small models, standard (former lean), minimal for capable models; applies next message.", Enum: []string{"guided", "standard", "minimal"}},
					"lean_prompt":                 {Type: "boolean", Description: "set: lean system-prompt profile for frontier models"},
					"personality":                 {Type: "string", Description: "set: the default personality applied in every workspace (Settings → Agent → Default personality); empty = none. For one workspace only, use update_system_prompt instead"},
					"timezone":                    {Type: "string", Description: "set: Personal IANA timezone (Settings → Profile), e.g. Europe/Paris or America/Martinique. Empty restores the server default. Used for agent time, dates without offsets and new cron schedules; existing jobs keep their timezone."},
					"reasoning_effort":            {Type: "string", Description: "set: One of: low, medium, high, xhigh, default (the model decides which it accepts — Qwen3.8-Flash-Next: low/medium/xhigh; gpt-oss: low/medium/high)", Enum: []string{"low", "medium", "high", "xhigh", "default"}},
				},
				Required: []string{"action"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "webhook",
			Description: "Manage the user's inbound webhooks (Settings → Webhooks): an external system POSTs to a Prism URL and the payload becomes a message to you. Actions: list, add, update or remove. add/update accept a name, optional prompt wrapping the payload — use {{content}} where it goes — optional deliver to push your answer to a configured channel, and optional respond for a synchronous reply; update/remove use the id from list. add returns the URL and the token the caller must send as X-Prism-Token. Each webhook runs in its own session so feeds never pollute the user's chat.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"action":  {Type: "string", Description: "One of: list, add, update, remove — update edits an existing webhook in place (URL and token unchanged)", Enum: []string{"list", "add", "update", "remove"}},
					"name":    {Type: "string", Description: "add/update: a short label, e.g. 'github-ci'"},
					"prompt":  {Type: "string", Description: "add/update: instructions wrapping the payload, e.g. 'Summarize this CI event in one line: {{content}}'"},
					"deliver": {Type: "string", Description: "add/update: One of: telegram, slack, webex, teams — push the answer there too (empty = none)", Enum: []string{"telegram", "slack", "webex", "teams"}},
					"respond": {Type: "boolean", Description: "add/update: reply synchronously with your answer in the HTTP response (off by default)"},
					"session": {Type: "string", Description: "add/update: chat session (workspace) the turn runs in — empty = a dedicated webhook-<id> session so the feed never lands in a human chat"},
					"model":   {Type: "string", Description: "add/update: model for this webhook's turns — empty = deployment default"},
					"enabled": {Type: "boolean", Description: "update: false pauses the webhook (callers get 403), true resumes it"},
					"id":      {Type: "string", Description: "update/remove: the webhook id from list"},
				},
				Required: []string{"action"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "pim_source",
			Description: "Read or change where the user's calendar, tasks and notes come from (Settings → Calendar / Notes): status; set (calendar=auto|local|caldav|google|microsoft, tasks=auto|local|caldav|todoist); connect_caldav (url, user, password_secret = the NAME of a secret stored with request_secret, optional event_path/task_path — the connection is tested before anything is saved); disconnect_caldav; connect_todoist (token_secret = secret name, validated first); disconnect_todoist; set_notes_vault (path of a Markdown vault mounted in the server container); use_builtin_notes. Google and Microsoft accounts need a browser OAuth sign-in: guide the user to Settings → Calendar for those.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"action":          {Type: "string", Description: "One of: status, set, connect_caldav, disconnect_caldav, connect_todoist, disconnect_todoist, set_notes_vault, use_builtin_notes", Enum: []string{"status", "set", "connect_caldav", "disconnect_caldav", "connect_todoist", "disconnect_todoist", "set_notes_vault", "use_builtin_notes"}},
					"calendar":        {Type: "string", Description: "set: One of: auto, local, caldav, google, microsoft", Enum: []string{"auto", "local", "caldav", "google", "microsoft"}},
					"tasks":           {Type: "string", Description: "set: One of: auto, local, caldav, todoist", Enum: []string{"auto", "local", "caldav", "todoist"}},
					"url":             {Type: "string", Description: "connect_caldav: server URL (e.g. https://cloud.example.com/remote.php/dav)"},
					"user":            {Type: "string", Description: "connect_caldav: login"},
					"password_secret": {Type: "string", Description: "connect_caldav: NAME of the secret holding the password (request_secret first)"},
					"event_path":      {Type: "string", Description: "connect_caldav: optional calendar collection path (auto-discovered when omitted)"},
					"task_path":       {Type: "string", Description: "connect_caldav: optional task collection path (auto-discovered when omitted)"},
					"token_secret":    {Type: "string", Description: "connect_todoist: NAME of the secret holding the API token (request_secret first)"},
					"path":            {Type: "string", Description: "set_notes_vault: absolute directory of the vault as seen by the server container"},
				},
				Required: []string{"action"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "channel",
			Description: "Messaging channels for this user (Settings → Channels): status; telegram_connect (token_secret = the NAME of a secret holding the BotFather token, stored with request_secret — the token is checked against Telegram before it is saved; the user then sends /start to the bot to link the chat); telegram_unlink. Slack is deployment-wide (global admin, Settings → Channels) and Webex is per group (group admin, admin console): guide the user there for those.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"action":       {Type: "string", Description: "One of: status, telegram_connect, telegram_unlink", Enum: []string{"status", "telegram_connect", "telegram_unlink"}},
					"token_secret": {Type: "string", Description: "telegram_connect: NAME of the secret holding the bot token"},
				},
				Required: []string{"action"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "list_files",
			Description: "List files and directories in the workspace.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"path": {Type: "string", Description: "Directory path relative to /workspace (default: .)"},
				},
				Required: []string{},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "delete_file",
			Description: "Delete a file from the workspace.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"path": {Type: "string", Description: "File path relative to /workspace"},
				},
				Required: []string{"path"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "install_packages",
			Description: "Install workspace libraries with apt or pip. The deployment handles privileges and records successful installations for restoration. Python user libraries persist in the workspace. Installation failures are reported; do not claim success on failure.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"manager":  {Type: "string", Description: "Package manager: apt or pip", Enum: []string{"apt", "pip"}},
					"packages": {Type: "string", Description: "Space-separated list of packages to install"},
				},
				Required: []string{"manager", "packages"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "widget",
			Description: "Dashboard widgets — the default interface for requested interactive tools/apps and persistent views, even when the user does not say widget. Embed Docker apps using their returned browser URL or call their backend from a widget; a service link alone is not dashboard integration. Honor requests for a separate app or backend-only tool. Answer ordinary questions and one-off results in chat. Widgets are self-contained HTML/JS panels displayed in iframes (see the widget guidelines in the system prompt). Actions: add (title+content required; id optional, auto-derived by slugifying the title if omitted), update (id + any of title/content/cols/height; only provided fields change), remove (id), list. Before update/remove, call list and copy the exact id from its output — never guess an id from memory; remove ONLY when the user explicitly asked for that widget to go. add/update return a screenshot of the rendered widget plus console errors — inspect them and fix any problem before telling the user the widget is ready. Group sharing (multi-user): list_shared (browse widgets/dashboards your group published), add_shared (add one to THIS board — id is the numeric id from list_shared), share (publish a widget of THIS board to your group — id is the widget's id from list; set kind=dashboard to share the whole board; add group=<name> only if you belong to several groups), unshare (remove an item from the group gallery — id is the numeric id from list_shared; only the user's own shares, or anyone's if they admin the group; copies already added to boards are kept).",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"action":      {Type: "string", Description: "One of: add, update, remove, list, list_shared, add_shared, share, unshare", Enum: []string{"add", "update", "remove", "list", "list_shared", "add_shared", "share", "unshare"}},
					"id":          {Type: "string", Description: "Widget ID (add: optional, derived from title; update/remove/share: the id from list). For add_shared/unshare: the NUMERIC id from list_shared."},
					"kind":        {Type: "string", Description: "For list_shared/share: 'widget' (default) or 'dashboard' (the whole board)."},
					"group":       {Type: "string", Description: "For share: which group to publish to, by name — only needed when you belong to several groups."},
					"description": {Type: "string", Description: "For share: optional short description of what the widget/dashboard does (max 1000 characters). Prism captures its preview automatically."},
					"title":       {Type: "string", Description: "Widget title shown in the card header"},
					"content":     {Type: "string", Description: "Complete self-contained HTML for the widget (include <style> and <script> tags as needed)"},
					"cols":        {Type: "integer", Description: "Width: 1=small (default), 2=medium, 3=full-width"},
					"height":      {Type: "integer", Description: "Height in pixels (default: 280)"},
					"resources":   {Type: "array", Items: &ollama.ToolProperty{Type: "string"}, Description: "Optional dedicated backends: tool:name, cron:name, file:data/path (IDs from resources list). Prism preserves shared resources; removes tracked dedicated tools/cron with the widget, retains data. Omit on update to keep existing links; [] clears links."},
				},
				Required: []string{"action"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "show_in_editor",
			Description: "Open a file in the user's editor. Does not return the file content — use read_file for that.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"path": {Type: "string", Description: "File path relative to /workspace"},
				},
				Required: []string{"path"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name: "cron",
			Description: "Manage scheduled cron jobs running inside the workspace container. Actions: list, add (name+schedule+command, plus a description), remove (name). Jobs also appear read-only in the user's Tasks list.\n" +
				"To deliver a result to the user on a messaging channel on a schedule, make the command POST a prompt to yourself with delivery enabled. Set \"deliver\" to \"telegram\", \"slack\", \"webex\" or \"teams\" (Webex/Teams post to the announcement conversation configured for this group in Admin → Shared agent), e.g.:\n" +
				"curl -s -X POST $PRISM_URL/api/chat -H \"Authorization: Bearer $PRISM_TOKEN\" -H 'Content-Type: application/json' -d '{\"message\":\"Summarize my unread emails in 5 bullet points\",\"session\":\"'$PRISM_SESSION'\",\"deliver\":\"telegram\"}'\n" +
				"ALWAYS use $PRISM_SESSION for \"session\" (never a hardcoded channel name like \"telegram\"/\"webex\") — it's the session you're in right now, and it carries THIS chat's knowledge base/MCP servers along to the scheduled run. A hardcoded literal creates a different, empty session with no tools.\n" +
				"Use \"deliver\" only when you want the model's ANSWER delivered. To post an exact text, push a raw line instead:\n" +
				"  Telegram: curl -s -X POST $PRISM_URL/api/telegram/send -H \"Authorization: Bearer $PRISM_TOKEN\" -d '{\"text\":\"Backup finished ✅\"}'\n" +
				"  Webex:    curl -s -X POST $PRISM_URL/api/webex/send -H \"Authorization: Bearer $PRISM_TOKEN\" -d '{\"text\":\"Bonjour à tous !\"}'  (posts to the group's announcement room)\n" +
				"($PRISM_URL/$PRISM_SESSION/$PRISM_TOKEN are available both ways: as real environment variables for a script's own os.environ lookups, and substituted directly into the command text for inline shell $VAR usage.)\n" +
				"SECRETS ARE NOT INJECTED INTO CRON JOBS (unlike exec_command): a scheduled script that reads os.environ['MY_SECRET'] silently fails. Fetch it over HTTP instead: curl -s \"$PRISM_URL/api/user/secrets/<name>?session=$PRISM_SESSION\" -H \"Authorization: Bearer $PRISM_TOKEN\" (JSON with a 'value' field).",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"action":      {Type: "string", Description: "One of: list, add, update, remove, enable, disable — disable pauses a job (kept, not run), enable resumes it; update changes schedule/command/description of an existing job in place", Enum: []string{"list", "add", "update", "remove", "enable", "disable"}},
					"name":        {Type: "string", Description: "Unique job identifier (e.g. 'daily-backup', 'sync-feed')"},
					"schedule":    {Type: "string", Description: "Cron expression (e.g. '*/5 * * * *' every 5 min, '0 9 * * 1-5' weekdays 9am)"},
					"command":     {Type: "string", Description: "Shell command to run (e.g. 'python3 /workspace/myscript.py >> /workspace/logs/myscript.log 2>&1')"},
					"description": {Type: "string", Description: "Required for 'add': one short human sentence explaining what this job does and which widget/dashboard it feeds, so the user can tell at a glance what it's for (e.g. 'Refreshes the weather widget's data every 30 min')."},
				},
				Required: []string{"action"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "http_request",
			Description: "Make an HTTP request and return the response. For GET requests to HTML pages, returns readable text. For APIs and other content types, returns the raw response body. For JS-heavy SPAs use browser_get instead.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"method":  {Type: "string", Description: "HTTP method: GET, POST, PUT, DELETE, PATCH (default: GET)"},
					"url":     {Type: "string", Description: "The URL to request (http or https)"},
					"headers": {Type: "object", Description: "Optional HTTP headers as key/value pairs (e.g. {\"Authorization\": \"Bearer token\", \"Content-Type\": \"application/json\"})"},
					"body":    {Type: "string", Description: "Request body for POST/PUT/PATCH requests (e.g. JSON string)"},
				},
				Required: []string{"url"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "web_search",
			Description: "Search the web. Returns titles, URLs, and snippets for the top results. Use http_request or browser_get to read a full page afterwards.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"query": {Type: "string", Description: "The search query"},
				},
				Required: []string{"query"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "deep_research",
			Description: "Run multi-round, in-depth web research on a question. Iteratively plans, searches the web, reads pages, and synthesizes an evolving report until comprehensive, then returns a long Markdown report with sources. Use for open-ended questions needing many sources (comparisons, surveys, 'everything about X'); not for a single quick lookup (use web_search for that). Slow — runs several search+read+LLM rounds.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"question":   {Type: "string", Description: "The research question to investigate in depth"},
					"max_rounds": {Type: "integer", Description: "Max research rounds (default 4, max 10). More rounds = deeper but slower."},
				},
				Required: []string{"question"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "skill",
			Description: "Reusable skills library. Save a procedure you worked out OR that the user walked you through (action=add) so you can recall it reliably later; an index of every saved skill (name + when-to-use) is always in your system prompt, every conversation, with no similarity matching — unlike save_learning, which only surfaces when the new message happens to embed close to what you saved. action=get loads a skill's full steps; action=list / delete also available. If the user spends real time teaching you how to handle a kind of task, save it here, not (only) as a learning.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"action":      {Type: "string", Description: "add, get, list, or delete", Enum: []string{"add", "save", "update", "get", "list", "delete"}},
					"name":        {Type: "string", Description: "Skill name (required for add/get/delete)"},
					"description": {Type: "string", Description: "One-line summary (for add)"},
					"when_to_use": {Type: "string", Description: "When this skill applies, shown in the index (for add)"},
					"body":        {Type: "string", Description: "The full procedure / steps, Markdown (for add)"},
				},
				Required: []string{"action"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "editor",
			Description: "Read or update the user's current note, email draft, task form or calendar form in the browser. With Mail open, action=open app=email opens a new composer; pass folder and uid to draft a reply with the original quoted. Open returns the draft and its revision; it never replaces an existing draft. Then update requested fields with that revision. Otherwise read first. If the user edits or switches, read again and reconsider. Notes and email drafts are saved; task/calendar changes stay in the form. NEVER sends mail. Use email to send only when requested.",
			Parameters: ollama.ToolParameters{Type: "object", Properties: map[string]ollama.ToolProperty{
				"action":      {Type: "string", Description: "open a mail composer, read or update", Enum: []string{"open", "read", "update"}},
				"app":         {Type: "string", Description: "open only: email. Mail must be open in this browser."},
				"folder":      {Type: "string", Description: "open only: original email folder, paired with uid; defaults to INBOX."},
				"uid":         {Type: "integer", Description: "open only: message UID to reply to. Omit for a new email."},
				"revision":    {Type: "string", Description: "Exact revision returned by read; required for update."},
				"offset":      {Type: "integer", Description: "read only: body character offset, follow next_offset while truncated."},
				"title":       {Type: "string", Description: "Note, task or event title. Omit unchanged fields."},
				"tags":        {Type: "string", Description: "Note tags, comma-separated."},
				"to":          {Type: "string", Description: "Email recipients."},
				"cc":          {Type: "string", Description: "Email copy recipients; comma-separated. Empty clears them."},
				"bcc":         {Type: "string", Description: "Email blind-copy recipients; comma-separated. Empty clears them."},
				"subject":     {Type: "string", Description: "Email subject."},
				"body":        {Type: "string", Description: "Replacement editable body. Read all pages first. Mail preserves its separate original-message quote automatically. Empty string clears the editable body."},
				"priority":    {Type: "string", Description: "Task priority.", Enum: []string{"low", "normal", "high"}},
				"due":         {Type: "string", Description: "Task due date/time, ISO format in editor timezone unless offset supplied. Empty clears it; new task form uses date only."},
				"start":       {Type: "string", Description: "Event start, ISO date/time or YYYY-MM-DD for all-day. Changing start alone preserves duration. Times without offset use editor timezone."},
				"end":         {Type: "string", Description: "Event end. All-day end is exclusive (day after last included day)."},
				"all_day":     {Type: "boolean", Description: "Event all-day flag."},
				"location":    {Type: "string", Description: "Event location; empty clears it."},
				"description": {Type: "string", Description: "Event description; empty clears it."},
			}, Required: []string{"action"}},
		},
	},

	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "note",
			Description: "Personal notes, shared across the dashboard. For the currently open note, prefer editor read/update to include unsaved text and show changes in place. action=add|list|update|delete. delete moves to trash; prism_help topic=notes explains versions and recovery. update/delete: copy the exact id from a fresh list call — never guess or recall one. delete ONLY the note the user explicitly asked to delete, never as cleanup or preparation for another task. Notes have a title, body (Markdown) and comma-separated tags. Use to remember free-form information the user wants kept — and proactively offer to save substantial outputs (deep_research reports, summaries, drafts) as a note so they persist in the Notes app. To embed an image (from a URL, or a file already in the workspace): save/download it under workspace/data/... (wget's path param, e.g. \"data/notes/photo.png\") — NOT elsewhere, /api/file forces text/plain and breaks images — then reference it in the body as Markdown ![alt](/data/notes/photo.png) (the /data/ prefix is what makes it a real, browsable URL).",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"action": {Type: "string", Description: "add, list, update, delete, share (publish one of your notes to your group, read-only for members; re-sharing updates the copy) or unshare (remove a group-shared note — its id from the group-shared list; author or group admin only)", Enum: []string{"add", "list", "update", "delete", "share", "unshare"}},
					"id":     {Type: "string", Description: "Note id from list, used for update/delete/share/unshare. Opaque: a number for local notes, or a file path like \"folder/Note.md\" when a Markdown vault is connected."},
					"title":  {Type: "string", Description: "Note title. On update, omit it to leave the title unchanged."},
					"body":   {Type: "string", Description: "Note body (Markdown). On update, omit it to leave the body unchanged; pass an empty string to clear it."},
					"tags":   {Type: "string", Description: "Comma-separated tags. On update, omit them to leave the tags unchanged."},
				},
				Required: []string{"action"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "task",
			Description: "Personal tasks. Update takes id and only changed fields. action=add|update|list|done|reopen|delete. Tasks have a title, priority (low|normal|high) and optional due date. list hides completed tasks unless include_done=true.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"action":       {Type: "string", Description: "add, update, list, done, reopen, or delete", Enum: []string{"add", "update", "list", "done", "reopen", "delete"}},
					"id":           {Type: "string", Description: "Task id from list, used for update/done/reopen/delete. Opaque: a number locally, or an object path when a CalDAV account is connected."},
					"title":        {Type: "string", Description: "Task title (for add/update)"},
					"priority":     {Type: "string", Description: "low, normal, or high", Enum: []string{"low", "normal", "high"}},
					"due":          {Type: "string", Description: "update: omit to keep, empty string clears. Due date, e.g. '2026-07-01 09:00' or '2026-07-01'"},
					"query":        {Type: "string", Description: "list: title contains this text"},
					"filter":       {Type: "string", Description: "list: optional deadline or priority filter", Enum: []string{"all", "today", "overdue", "upcoming", "high"}},
					"include_done": {Type: "boolean", Description: "Include completed tasks when listing"},
				},
				Required: []string{"action"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "email",
			Description: "Email: for the currently open composer use editor read/update (does not send). read returns readable text and links; if truncated=true, read the same folder/uid with offset=next_offset for the rest. list/read/search/send/reply, mark_read/mark_unread, move/archive/trash. folder defaults to INBOX; always keep folder with uid. folders lists exact names; create_folder/rename_folder/delete_folder manage folders (delete requires empty). Create/rename accept simple names; Prism handles provider prefixes and returns the actual folder path. Rules: rules lists, rule_save creates/updates by name, rule_delete removes, rule_preview shows matches without changing mail, rules_apply runs now. Enabled rules run every minute on INBOX including existing mail, without a model. Use prism_help topic=email for the workflow.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"action":          {Type: "string", Description: "Email operation. config reads non-secret settings when no configuration fields are supplied; supplying fields saves them. It does not test the connection.", Enum: []string{"config", "list", "read", "search", "send", "reply", "folders", "create_folder", "rename_folder", "delete_folder", "move", "archive", "trash", "mark_read", "mark_unread", "rules", "rule_save", "rule_delete", "rule_preview", "rules_apply"}},
					"folder":          {Type: "string", Description: "Source folder, exact name from folders; default INBOX. UIDs are local to this folder."},
					"target":          {Type: "string", Description: "Destination folder for move/rule_save; new name for rename_folder."},
					"offset":          {Type: "integer", Description: "Default 0. list: messages to skip. read: text character offset; use next_offset from the previous result."},
					"name":            {Type: "string", Description: "Rule name; rule_save updates an existing rule of that name, preserving omitted fields."},
					"rule_field":      {Type: "string", Description: "Header matched by a rule", Enum: []string{"from", "to", "subject"}},
					"rule_contains":   {Type: "string", Description: "Case-insensitive text to match in the header."},
					"rule_action":     {Type: "string", Description: "Rule operation", Enum: []string{"move", "mark_read"}},
					"enabled":         {Type: "boolean", Description: "rule_save: automatic execution every minute (default true); false pauses."},
					"to":              {Type: "string", Description: "Recipient (send); defaults to original sender for reply"},
					"cc":              {Type: "string", Description: "Copy recipients (send/reply), comma-separated"},
					"bcc":             {Type: "string", Description: "Blind-copy recipients (send/reply), comma-separated; hidden from message headers"},
					"subject":         {Type: "string", Description: "Subject (send)"},
					"body":            {Type: "string", Description: "Message body (send/reply)"},
					"uid":             {Type: "integer", Description: "Message UID from list/search (read/reply)"},
					"query":           {Type: "string", Description: "Search query (search)"},
					"limit":           {Type: "integer", Description: "Max messages to return (list/search, default 20)"},
					"imap_host":       {Type: "string", Description: "IMAP server host (config)"},
					"imap_port":       {Type: "integer", Description: "IMAP port (config, default 993)"},
					"smtp_host":       {Type: "string", Description: "SMTP server host (config)"},
					"smtp_port":       {Type: "integer", Description: "SMTP port (config, default 587; 465 = implicit TLS)"},
					"user":            {Type: "string", Description: "Account username/email (config)"},
					"password":        {Type: "string", Description: "Legacy only: account password. Prefer request_secret then password_secret; raw passwords may appear in conversation logs."},
					"password_secret": {Type: "string", Description: "config: NAME of a secret created with request_secret; its value is stored as the mailbox password"},
					"from":            {Type: "string", Description: "From address if different from user (config)"},
					"signature":       {Type: "string", Description: "config: plain-text signature for new Mail drafts; empty disables it. Direct send/reply use the body exactly as supplied."},
					"security":        {Type: "string", Description: "config: One of: ssl, starttls — ssl = implicit TLS (993/465, the default), starttls = plain port upgraded (143/587, e.g. ProtonMail Bridge)", Enum: []string{"ssl", "starttls"}},
					"insecure":        {Type: "boolean", Description: "config: accept a self-signed certificate (ProtonMail Bridge needs it)"},
					"list_limit":      {Type: "integer", Description: "config: how many messages the Email app loads in the inbox (1–500, default 60)"},
				},
				Required: []string{"action"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "calendar",
			Description: "Personal calendar events. Update takes id and only changed fields; moving start keeps duration. action=add|update|list|delete. Events have a title, start (required), optional end, description and location. For list, optionally pass from/to to bound the range.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"action":      {Type: "string", Description: "add, update, list, or delete", Enum: []string{"add", "update", "list", "delete"}},
					"id":          {Type: "string", Description: "Event id from list, used for update/delete. Opaque: a number locally, or an object path when a CalDAV account is connected."},
					"title":       {Type: "string", Description: "Event title (for add/update)"},
					"description": {Type: "string", Description: "Event description"},
					"location":    {Type: "string", Description: "Event location"},
					"start":       {Type: "string", Description: "Start time, e.g. '2026-07-01 09:00' (required for add; omit on update to keep it)"},
					"all_day":     {Type: "boolean", Description: "All-day event. Use dates for start/end; end is exclusive (next day for one day)."},
					"end":         {Type: "string", Description: "End time; update: omit to keep duration, empty clears"},
					"from":        {Type: "string", Description: "List filter: range start"},
					"to":          {Type: "string", Description: "List filter: range end"},
				},
				Required: []string{"action"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "rag_search",
			Description: "Search the RAG knowledge base for relevant information from uploaded documents. Use this to answer questions based on the documentation available in a collection.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"query":      {Type: "string", Description: "The question or search query"},
					"collection": {Type: "string", Description: "Name of the document collection to search"},
					"limit":      {Type: "integer", Description: "Number of chunks to return (default: 5)"},
				},
				Required: []string{"query", "collection"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "rag_ingest",
			Description: "Add a document to a RAG collection so it can be retrieved later with rag_search. Use this for user-provided documents, reference material, or any content the user wants to query. For agent learnings use save_learning instead. Prefer source_path for files: PDF is parsed page by page, PPTX is converted to PDF first, anything else is indexed as text. ONE file per call — for a folder, list_files then ingest each file into the same collection.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"collection":  {Type: "string", Description: "Collection name (created automatically if it doesn't exist)"},
					"source":      {Type: "string", Description: "A descriptive name for this document (e.g. 'api-docs', 'meeting-notes-2025'). Defaults to the filename when source_path is used."},
					"content":     {Type: "string", Description: "The full text content to index (use for inline text). Omit when using source_path."},
					"source_path": {Type: "string", Description: "Path to ONE file inside the workspace (relative to workspace root). Directories are not accepted — ingest their files one at a time."},
				},
				Required: []string{"collection"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "rag_manage",
			Description: "Inspect, describe or delete RAG collections. Actions: list (all collections, or the documents of one collection if collection is given), delete (one document if document is given, else the entire collection), describe (set the one-line description shown in Settings → Knowledge and in your own prompt — do it for every collection you create so future turns know what it holds).",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"action":      {Type: "string", Description: "One of: list, delete, describe", Enum: []string{"list", "delete", "describe"}},
					"collection":  {Type: "string", Description: "Collection name (required for delete and describe)"},
					"document":    {Type: "string", Description: "Document filename (delete action — omit to delete the whole collection)"},
					"description": {Type: "string", Description: "describe action: what the collection holds, one line"},
				},
				Required: []string{"action"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "add_attachment",
			Description: "Attach a file from the workspace to your response. Images (jpg, png, webp) are displayed inline in your reply. Other file types will be made available for download. Only use paths returned by other tools or known workspace locations — never invent paths.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"path": {Type: "string", Description: "Workspace-relative path to the file to attach"},
				},
				Required: []string{"path"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "save_user_info",
			Description: "Save a fact about the user to their permanent profile. Call this whenever the user explicitly states something about themselves. Same topic overwrites the previous value.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"topic":   {Type: "string", Description: "Short stable key, e.g. 'diet', 'job', 'location', 'hobbies'"},
					"content": {Type: "string", Description: "The fact as stated by the user"},
				},
				Required: []string{"topic", "content"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "save_learning",
			Description: "Save a one-off lesson or gotcha to the permanent agent-learnings knowledge base. Call this when the user confirms that something complex finally worked, or a non-obvious solution was found. Retrieval is NOT reliable: it's a per-turn similarity search against the new message, top 3 above a threshold, nothing if the wording doesn't match closely — no fallback, no signal on a miss. For a repeatable PROCEDURE the user is teaching you (how to handle a kind of ticket/task), use the `skill` tool instead — skills are always listed in full every conversation, with no similarity gate.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"title":   {Type: "string", Description: "Short descriptive title (e.g. 'ComfyUI install on prism-workspace')"},
					"content": {Type: "string", Description: "The full lesson: what the problem was, what failed, what finally worked, and any gotchas to remember."},
				},
				Required: []string{"title", "content"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "search_history",
			Description: "Search or read archived conversations in your personal or shared group scope. query searches. session + message_id reads one exact message as serialized text; follow nextOffset with offset for the rest. session alone reads a chronological page; before continues older pages.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"query":      {Type: "string", Description: "Keywords to search for (e.g. 'postgres password', 'lisbon offsite plan')"},
					"session":    {Type: "string", Description: "Known conversation session ID to read, instead of searching"},
					"before":     {Type: "integer", Description: "Read messages older than this ID; omit for the newest page"},
					"message_id": {Type: "integer", Description: "Read this exact message ID from a search result; requires session"},
					"offset":     {Type: "integer", Description: "Continue reading the same message_id at its returned nextOffset"},
					"limit":      {Type: "integer", Description: "Max results (default 15)"},
				},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name: "register_tool",
			Description: "Write a Python script that becomes a callable tool, named after its own header — no filename to pick or keep in sync. " +
				"The script must start with exactly this comment (one line, valid JSON): " +
				"# TOOL: {\"name\":\"...\",\"description\":\"...\",\"when_to_use\":\"...\",\"usage\":\"...\",\"parameters\":{\"type\":\"object\",\"properties\":{\"arg\":{\"type\":\"string\",\"description\":\"...\"}},\"required\":[\"arg\"]}}. " +
				"Always fill \"when_to_use\" (the situations this tool is for — this is how you'll recognise it later, don't rely on the name) and \"usage\" (how to call it, gotchas, an example); both are optional but strongly recommended. " +
				"Arguments arrive as a JSON string in sys.argv[1]. Print the result to stdout. " +
				"The tool is immediately callable, by its header's \"name\", right after registration.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"code": {Type: "string", Description: "Complete Python script. Must contain a # TOOL: {...} header line (all on one line) — its \"name\" is what you'll call the tool by."},
				},
				Required: []string{"code"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "list_tools",
			Description: "List all custom tools in this workspace, each with its source-file path so you can inspect or edit it directly with read_file/write_file/edit. Tools shipped with Prism are labelled and must not be edited.",
			Parameters: ollama.ToolParameters{
				Type:       "object",
				Properties: map[string]ollama.ToolProperty{},
				Required:   []string{},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "browser_get",
			Description: "Fetch a URL using a headless Chromium browser (Playwright) and return the page as a reader sees it. Use for JS-heavy pages, SPAs, sites that block plain HTTP, and for any local HTML file — a page whose content is drawn by scripts has no readable source. Optionally evaluate a JavaScript expression to extract specific data.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"url":    {Type: "string", Description: "URL to navigate to: http://, https://, or file:///workspace/... for a local HTML file (e.g. a chat attachment saved under file:///workspace/uploads/)"},
					"script": {Type: "string", Description: "Optional JS expression evaluated in the page context (e.g. 'document.title' or 'Array.from(document.querySelectorAll(\"h2\")).map(e=>e.textContent)'). If omitted, returns the full readable page text."},
				},
				Required: []string{"url"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "browser_act",
			Description: `Interact with a web page using a sequence of actions. Cookies persist across calls so you can log in once and reuse the session. Use for login flows, form submission, multi-step navigation, widget preview/debugging, or any site requiring interaction. Console messages (console.log, console.error, uncaught exceptions) are always captured automatically and returned as a {"action":"console","messages":[...]} entry — no special action needed.`,
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"url":     {Type: "string", Description: "Initial URL to navigate to before running actions. Omit to reuse the current session page."},
					"actions": {Type: "array", Description: `List of action objects to execute in order. Each object must have a "type" field. Supported types: navigate (url), click (selector), type (selector,text), clear (selector), select (selector,value), wait_for (selector), wait_ms (ms), screenshot, evaluate (expression), get_text (selector). Console output is captured automatically. Do NOT use "wait", "timeMs" or "console" — they do not exist.`},
				},
				Required: []string{"actions"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "notify",
			Description: "Send a notification to the dashboard (appears as a toast and in the bell). Set delay_seconds for reminders — more reliable than nohup/sleep.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"title":         {Type: "string", Description: "Short notification title"},
					"message":       {Type: "string", Description: "Optional detail message"},
					"level":         {Type: "string", Description: "Severity: info (default), success, warning, error", Enum: []string{"info", "success", "warning", "error"}},
					"delay_seconds": {Type: "integer", Description: "Delay before sending (0 = immediate, e.g. 120 = 2 minutes from now)"},
				},
				Required: []string{"title"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "request_secret",
			Description: "Request a sensitive value (API key, password, token) from the user via a secure dialog. Stored encrypted, never appears in chat. Available as an env var in exec_command (name uppercased: 'openai_key' → $OPENAI_KEY). Returns immediately if the secret already exists.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"name":        {Type: "string", Description: "Unique name (e.g. 'openai_key', 'github_token'); reuse the exact name from secrets list. PRISM_* and built-in integration credentials are reserved."},
					"description": {Type: "string", Description: "Human-readable description shown to the user in the dialog (e.g. 'OpenAI API key for the MCP server')"},
				},
				Required: []string{"name", "description"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "secrets",
			Description: "Manage stored secrets. Actions: list (names only, never values; includes your group's shared secrets), delete (name — personal secrets only), share (name + optional group — MOVES a personal secret to the group so every member's agent can use it; the value never transits the chat). To create a secret, use request_secret.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"action": {Type: "string", Description: "One of: list, delete, share", Enum: []string{"list", "delete", "share"}},
					"name":   {Type: "string", Description: "Secret name (delete / share)"},
					"group":  {Type: "string", Description: "share: group name — only needed when the user is in several groups"},
				},
				Required: []string{"action"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "mcp",
			Description: "Manage remote MCP (Model Context Protocol) servers. Actions: list (servers and their tools), add (name+url; for authenticated servers call request_secret first and pass its name as auth_secret), refresh (name; reconnect and update tools after a server update, keeping credentials and enabled state), remove (name), enable/disable (name). Changes apply immediately.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"action":      {Type: "string", Description: "One of: list, add, refresh, remove, enable, disable", Enum: []string{"list", "add", "refresh", "remove", "enable", "disable"}},
					"name":        {Type: "string", Description: "Short server name (e.g. 'github', 'linear')"},
					"url":         {Type: "string", Description: "HTTP endpoint of the MCP server (add action)"},
					"auth_secret": {Type: "string", Description: "Optional: name of a stored secret used as Bearer token (add action)"},
				},
				Required: []string{"action"},
			},
		},
	},
	{
		Type: "function",
		Function: ollama.ToolFunction{
			Name:        "update_system_prompt",
			Description: "Update your personality: name, tone, language, and behavior. Use this when the user asks you to change how you talk or present yourself.",
			Parameters: ollama.ToolParameters{
				Type: "object",
				Properties: map[string]ollama.ToolProperty{
					"personality": {Type: "string", Description: "New personality and behavior instructions (e.g. 'You are Alex, a concise French-speaking assistant...'). This replaces the current personality section."},
				},
				Required: []string{"personality"},
			},
		},
	},
}
