package chattool

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lkarlslund/koder/internal/chatrole"
	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/id"
	"github.com/lkarlslund/koder/internal/tools"
)

type fakeChatControl struct {
	statuses         []Status
	lastStart        StartRequest
	lastSessionID    id.ID
	lastOwnerChatID  id.ID
	lastParentChatID id.ID
	lastChatID       id.ID
	lastUpdate       UpdateRequest
	updateErr        error
}

func (f *fakeChatControl) ListChats(context.Context, id.ID) ([]Status, error) {
	return f.statuses, nil
}

func (f *fakeChatControl) StartChat(_ context.Context, sessionID, parentChatID id.ID, req StartRequest) (Status, error) {
	f.lastSessionID = sessionID
	f.lastParentChatID = parentChatID
	f.lastStart = req
	return f.statuses[0], nil
}

func (f *fakeChatControl) UpdateChat(_ context.Context, sessionID, ownerChatID, chatID id.ID, update UpdateRequest) (Status, error) {
	if f.updateErr != nil {
		return Status{}, f.updateErr
	}
	f.lastSessionID = sessionID
	f.lastOwnerChatID = ownerChatID
	f.lastChatID = chatID
	f.lastUpdate = update
	status := Status{ID: chatID}
	for _, item := range f.statuses {
		if item.ID == chatID {
			status = item
			break
		}
	}
	if update.Archived != nil {
		status.Archived = *update.Archived
	}
	if update.Title != "" {
		status.Title = update.Title
	}
	return status, nil
}

func testRuntime(control Control) tools.Runtime {
	return tools.Runtime{
		SessionID: "session-10",
		ChatID:    "chat-20",
		ChatRole:  chatrole.Orchestrator,
		Services:  RuntimeService(control),
	}
}

func TestNormalizeArgs(t *testing.T) {
	listArgs, err := (listTool{}).NormalizeArgs(map[string]string{"archived": "true"})
	if err != nil {
		t.Fatal(err)
	}
	if listArgs["archived"] != "true" {
		t.Fatalf("unexpected list args: %#v", listArgs)
	}

	args, err := (startTool{}).NormalizeArgs(map[string]string{"profile": " execution ", "objective": " do it ", "milestone_key": " M001 ", "title": "Worker"})
	if err != nil {
		t.Fatal(err)
	}
	if args["profile"] != "execution" || args["objective"] != "do it" || args["milestone_key"] != "M001" || args["title"] != "Worker" {
		t.Fatalf("unexpected normalized args: %#v", args)
	}
	if _, err := (startTool{}).NormalizeArgs(map[string]string{"profile": "missing", "objective": "do it"}); err == nil || !strings.Contains(err.Error(), "not registered") {
		t.Fatalf("expected invalid profile error, got %v", err)
	}
	if _, err := (startTool{}).NormalizeArgs(map[string]string{"profile": "execution"}); err == nil || !strings.Contains(err.Error(), "objective") {
		t.Fatalf("expected objective error, got %v", err)
	}

	sendArgs, err := (messageTool{}).NormalizeArgs(map[string]string{"chat_id": " #child ", "message": " continue this ", "delivery": "steer"})
	if err != nil {
		t.Fatal(err)
	}
	if sendArgs["chat_id"] != "child" || sendArgs["message"] != "continue this" || sendArgs["delivery"] != "steer" {
		t.Fatalf("unexpected send args: %#v", sendArgs)
	}
	if _, err := (messageTool{}).NormalizeArgs(map[string]string{"chat_id": "child", "delivery": "queue"}); err == nil || !strings.Contains(err.Error(), "message") {
		t.Fatalf("expected message error, got %v", err)
	}

	cancelArgs, err := (cancelTool{}).NormalizeArgs(map[string]string{"hard": "false"})
	if err != nil {
		t.Fatal(err)
	}
	if cancelArgs["hard"] != "false" {
		t.Fatalf("unexpected cancel args: %#v", cancelArgs)
	}

	archiveArgs, err := (archiveTool{}).NormalizeArgs(map[string]string{"chat_id": " #child ", "archived": "false"})
	if err != nil {
		t.Fatal(err)
	}
	if archiveArgs["chat_id"] != "child" || archiveArgs["archived"] != "false" {
		t.Fatalf("unexpected archive args: %#v", archiveArgs)
	}
	if _, err := (archiveTool{}).NormalizeArgs(map[string]string{"archived": "true"}); err == nil || !strings.Contains(err.Error(), "chat_id") {
		t.Fatalf("expected archive chat_id error, got %v", err)
	}
	if _, err := (archiveTool{}).NormalizeArgs(map[string]string{"archived": "maybe"}); err == nil {
		t.Fatal("expected archived bool error")
	}

	renameArgs, err := (renameTool{}).NormalizeArgs(map[string]string{"title": " Restored "})
	if err != nil {
		t.Fatal(err)
	}
	if renameArgs["title"] != "Restored" {
		t.Fatalf("unexpected rename args: %#v", renameArgs)
	}
	if _, err := (renameTool{}).NormalizeArgs(map[string]string{}); err == nil || !strings.Contains(err.Error(), "title") {
		t.Fatalf("expected title error, got %v", err)
	}
}

func TestChatsResourceIsModelFacingAndDispatches(t *testing.T) {
	control := &fakeChatControl{statuses: []Status{{ID: "child", Title: "Worker", Role: chatrole.Execution, State: RunStateIdle}}}
	runtime := testRuntime(control)
	definition, enabled := tools.DefinitionFor(tools.Chats, runtime)
	if !enabled || !strings.Contains(string(definition.Function.Parameters), `"restore"`) {
		t.Fatalf("expected chats resource actions, got enabled=%v definition=%#v", enabled, definition)
	}
	parameters := string(definition.Function.Parameters)
	for _, action := range []string{`"queue"`, `"steer"`, `"interrupt"`} {
		if !strings.Contains(parameters, action) {
			t.Fatalf("expected delivery action %s in %s", action, parameters)
		}
	}
	if strings.Contains(parameters, `"send"`) || strings.Contains(parameters, `"wait"`) {
		t.Fatalf("obsolete send/wait API remained in schema: %s", parameters)
	}
	if _, enabled := tools.DefinitionFor(tools.ChatList, runtime); enabled {
		t.Fatal("legacy chat_list remained model-visible")
	}
	if _, exists := tools.Lookup(tools.ChatSend); exists {
		t.Fatal("obsolete chat_send tool remained registered")
	}
	result, err := tools.Call(context.Background(), tools.Options{Runtime: runtime, Request: tools.Request{
		Tool: tools.Chats,
		Args: map[string]string{"action": "restore", "chat_id": "child"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if control.lastUpdate.Archived == nil || *control.lastUpdate.Archived || control.lastChatID != "child" {
		t.Fatalf("restore did not dispatch to chat archive handler: update=%#v chat=%q", control.lastUpdate, control.lastChatID)
	}
	stored, ok := result.Stored.(tools.ChatListStoredResult)
	if !ok || len(stored.Items) != 1 || stored.Items[0].ID != "child" {
		t.Fatalf("unexpected stored result: %#v", result.Stored)
	}
}

func TestChatResultIncludesDeliveryNotice(t *testing.T) {
	result, err := chatResult(tools.Chats, Status{ID: "child", DeliveryNotice: "The chat was interrupted to get your message."})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Output, "The chat was interrupted to get your message.") {
		t.Fatalf("delivery notice missing from result: %q", result.Output)
	}
}

func TestChatsResourceRespectsExecutionRole(t *testing.T) {
	runtime := testRuntime(&fakeChatControl{})
	runtime.ChatRole = chatrole.Execution
	if _, enabled := tools.DefinitionFor(tools.Chats, runtime); enabled {
		t.Fatal("execution chat was offered chat coordination resource")
	}
}

func TestChatsResourceFiltersDisabledFamilyAndAction(t *testing.T) {
	runtime := testRuntime(&fakeChatControl{})
	runtime.AllowedTools = map[tools.ID]bool{chatMessage: false}
	definition, enabled := tools.DefinitionFor(tools.Chats, runtime)
	if !enabled {
		t.Fatal("disabling one action hid the whole chats resource")
	}
	params := string(definition.Function.Parameters)
	if strings.Contains(params, `"queue"`) || strings.Contains(params, `"steer"`) || strings.Contains(params, `"interrupt"`) || !strings.Contains(params, `"start"`) {
		t.Fatalf("disabled action was not filtered: %s", params)
	}
	runtime.AllowedTools[tools.Chats] = false
	if _, enabled := tools.DefinitionFor(tools.Chats, runtime); enabled {
		t.Fatal("disabled chats family remained model-visible")
	}
}

func TestListExecuteRequiresChatControlAndFormatsStoredOutput(t *testing.T) {
	_, err := (listTool{}).Call(context.Background(), tools.Options{Runtime: tools.Runtime{}, Request: tools.Request{}})
	if err == nil || !strings.Contains(err.Error(), "active persisted chat") {
		t.Fatalf("expected active chat error, got %v", err)
	}

	control := &fakeChatControl{statuses: []Status{{
		ID:              "chat-7",
		Title:           "Worker",
		Role:            chatrole.Execution,
		Backend:         domain.ChatBackendCodex,
		InteractionMode: domain.InteractionModeVoice,
		ModelID:         "gpt-test",
		State:           RunStateRunning,
		StatusText:      "Running",
	}, {
		ID:         "chat-8",
		Title:      "Archived",
		Role:       chatrole.Execution,
		Archived:   true,
		State:      RunStateIdle,
		StatusText: "Idle",
	}}}
	result, err := (listTool{}).Call(context.Background(), tools.Options{Runtime: testRuntime(control), Request: tools.Request{Tool: domain.ToolKindChatList}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Output, "Worker") {
		t.Fatalf("expected stored chat output, got %q", result.Output)
	}
	if !strings.Contains(result.Output, "[backend:codex] [interaction:voice]") {
		t.Fatalf("expected backend and interaction metadata, got %q", result.Output)
	}
	if strings.Contains(result.Output, "Archived") {
		t.Fatalf("expected archived chat hidden by default, got %q", result.Output)
	}
	result, err = (listTool{}).Call(context.Background(), tools.Options{Runtime: testRuntime(control), Request: tools.Request{Tool: domain.ToolKindChatList, Args: map[string]string{"archived": "true"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Output, "Archived") {
		t.Fatalf("expected archived chat with archived=true, got %q", result.Output)
	}
}

func TestStartUsesControlAndReportsNoPollingContract(t *testing.T) {
	control := &fakeChatControl{statuses: []Status{{
		ID:         "chat-9",
		Title:      "Worker",
		Role:       chatrole.Execution,
		State:      RunStateRunning,
		StatusText: "Running",
	}}}
	result, err := (startTool{}).Call(context.Background(), tools.Options{Runtime: testRuntime(control), Request: tools.Request{
		Tool: domain.ToolKindChatStart,
		Args: map[string]string{"profile": "execution", "objective": "Implement alpha", "milestone_key": "alpha", "title": "Worker", "isolation": "worktree", "backend": "codex", "model_id": "gpt-test", "permission_profile": "readonly", "disabled_tools": "session_start,chat_start"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if control.lastStart.Isolation != "worktree" || control.lastStart.Profile != chatrole.Execution || control.lastStart.Objective != "Implement alpha" || control.lastStart.MilestoneKey != "alpha" || control.lastStart.Title != "Worker" || control.lastStart.Backend != domain.ChatBackendCodex || control.lastStart.ModelID != "gpt-test" || control.lastStart.PermissionProfile != "readonly" || control.lastStart.ToolStates[domain.ToolKindSessionStart] || control.lastStart.ToolStates[domain.ToolKindChatStart] || control.lastSessionID != "session-10" || control.lastParentChatID != "chat-20" {
		t.Fatalf("unexpected control call: %#v", control)
	}
	if !strings.Contains(result.Output, "Worker") || !strings.Contains(result.Output, "reporting: automatic when the child chat becomes idle") || strings.Contains(result.Output, "Do not poll") {
		t.Fatalf("expected chat output with reporting guidance, got %q", result.Output)
	}
}

func TestStartDefinitionOnlyAllowsOrchestrationRoles(t *testing.T) {
	for _, role := range []domain.WorkflowRole{chatrole.General, chatrole.Orchestrator, chatrole.Planning} {
		if _, ok := (startTool{}).Definition(tools.Runtime{ChatRole: role}, tools.ToolSpec{}); !ok {
			t.Fatalf("expected %s to expose chat_start", role)
		}
	}
	for _, role := range []domain.WorkflowRole{chatrole.Execution, chatrole.Standalone} {
		if _, ok := (startTool{}).Definition(tools.Runtime{ChatRole: role}, tools.ToolSpec{}); ok {
			t.Fatalf("expected %s to hide chat_start", role)
		}
	}
}

func TestMessagePreviewIncludesDeliveryAndMessage(t *testing.T) {
	got := (messageTool{}).Preview(tools.Request{Args: map[string]string{
		"chat_id":  "child-chat",
		"message":  "Use jadx output",
		"delivery": "steer",
	}})
	if !strings.Contains(got, "child-chat") || !strings.Contains(got, "Use jadx output") {
		t.Fatalf("expected chat id and message in preview, got %q", got)
	}
}

func TestSendCancelArchiveRenameUseControl(t *testing.T) {
	control := &fakeChatControl{statuses: []Status{{
		ID:         "child-chat",
		Title:      "Worker",
		Role:       chatrole.Execution,
		State:      RunStateRunning,
		StatusText: "Running",
		Response:   "The child found the firmware gate.",
	}}}

	result, err := (messageTool{}).Call(context.Background(), tools.Options{Runtime: testRuntime(control), Request: tools.Request{
		Tool: chatMessage,
		Args: map[string]string{"chat_id": "child-chat", "message": "Use jadx output", "delivery": "steer"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if control.lastOwnerChatID != "chat-20" || control.lastChatID != "child-chat" || control.lastUpdate.Message != "Use jadx output" || control.lastUpdate.Delivery != DeliverySteer {
		t.Fatalf("unexpected send request: %#v", control)
	}
	if strings.Count(result.Output, "Target chat response:") != 1 || !strings.Contains(result.Output, "The child found the firmware gate.") {
		t.Fatalf("sealed child response missing or duplicated: %q", result.Output)
	}
	if result.Stored != nil {
		t.Fatalf("delivery acknowledgement should remain textual, got stored result %#v", result.Stored)
	}

	_, err = (cancelTool{}).Call(context.Background(), tools.Options{Runtime: testRuntime(control), Request: tools.Request{
		Tool: domain.ToolKindChatCancel,
		Args: map[string]string{"chat_id": "child-chat", "hard": "true"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !control.lastUpdate.Interrupt || !control.lastUpdate.Hard {
		t.Fatalf("unexpected cancel request: %#v", control.lastUpdate)
	}

	_, err = (archiveTool{}).Call(context.Background(), tools.Options{Runtime: testRuntime(control), Request: tools.Request{
		Tool: domain.ToolKindChatArchive,
		Args: map[string]string{"chat_id": "child-chat", "archived": "false"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if control.lastChatID != "child-chat" || control.lastUpdate.Archived == nil || *control.lastUpdate.Archived {
		t.Fatalf("unexpected archive request: %#v", control)
	}

	result, err = (renameTool{}).Call(context.Background(), tools.Options{Runtime: testRuntime(control), Request: tools.Request{
		Tool: domain.ToolKindChatRename,
		Args: map[string]string{"chat_id": "child-chat", "title": "Renamed"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if control.lastUpdate.Title != "Renamed" || !strings.Contains(result.Output, "Renamed") {
		t.Fatalf("unexpected rename result: update=%#v output=%q", control.lastUpdate, result.Output)
	}
}

func TestArchiveExecuteSurfacesArchiveRuleErrors(t *testing.T) {
	control := &fakeChatControl{updateErr: errors.New("cannot archive chat chat-20 while it is not idle")}
	_, err := (archiveTool{}).Call(context.Background(), tools.Options{Runtime: testRuntime(control), Request: tools.Request{
		Tool: domain.ToolKindChatArchive,
		Args: map[string]string{"chat_id": "child-chat", "archived": "true"},
	}})
	if err == nil || !strings.Contains(err.Error(), "not idle") {
		t.Fatalf("expected archive rule error, got %v", err)
	}
}

func TestArchiveRejectsCurrentChat(t *testing.T) {
	control := &fakeChatControl{}
	_, err := (archiveTool{}).Call(context.Background(), tools.Options{Runtime: testRuntime(control), Request: tools.Request{
		Tool: domain.ToolKindChatArchive,
		Args: map[string]string{"chat_id": "chat-20", "archived": "true"},
	}})
	if err == nil || !strings.Contains(err.Error(), "current chat") {
		t.Fatalf("expected current chat archive error, got %v", err)
	}
	if control.lastChatID != "" {
		t.Fatalf("archive should not call control for current chat, got %s", control.lastChatID)
	}
}

func TestCleanupArchivesIdleExecutionChildren(t *testing.T) {
	control := &fakeChatControl{statuses: []Status{{
		ID:           "chat-20",
		Title:        "Root",
		Role:         chatrole.Orchestrator,
		State:        RunStateRunning,
		ParentChatID: "",
	}, {
		ID:           "child-idle",
		ParentChatID: "chat-20",
		Title:        "Done worker",
		Role:         chatrole.Execution,
		State:        RunStateIdle,
	}, {
		ID:           "child-running",
		ParentChatID: "chat-20",
		Title:        "Busy worker",
		Role:         chatrole.Execution,
		State:        RunStateRunning,
		Busy:         true,
	}, {
		ID:           "side-chat",
		ParentChatID: "other-parent",
		Title:        "Side",
		Role:         chatrole.Execution,
		State:        RunStateIdle,
	}, {
		ID:           "child-plan",
		ParentChatID: "chat-20",
		Title:        "Planner",
		Role:         chatrole.Planning,
		State:        RunStateIdle,
	}}}
	result, err := (cleanupTool{}).Call(context.Background(), tools.Options{Runtime: testRuntime(control), Request: tools.Request{
		Tool: domain.ToolKindChatCleanup,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if control.lastChatID != "child-idle" || control.lastUpdate.Archived == nil || !*control.lastUpdate.Archived {
		t.Fatalf("expected cleanup to archive only idle execution child, got %#v", control)
	}
	if !strings.Contains(result.Output, "Archived 1 idle execution child chat") ||
		!strings.Contains(result.Output, "child-running") ||
		!strings.Contains(result.Output, "not idle") ||
		!strings.Contains(result.Output, "side-chat") ||
		!strings.Contains(result.Output, "not a direct child") ||
		!strings.Contains(result.Output, "child-plan") ||
		!strings.Contains(result.Output, "not an execution chat") {
		t.Fatalf("unexpected cleanup output: %q", result.Output)
	}
}

func TestIsolationSchemaAndValidation(t *testing.T) {
	for _, kind := range []tools.ID{tools.Chats, tools.ChatStart} {
		if !strings.Contains(tools.Info(kind).Parameters, `"isolation"`) {
			t.Fatalf("%s lacks isolation", kind)
		}
	}
	if _, err := (startTool{}).NormalizeArgs(map[string]string{"profile": "execution", "objective": "Implement", "isolation": "unknown"}); err == nil {
		t.Fatal("unknown isolation accepted")
	}
	if _, err := (worktreesTool{}).NormalizeArgs(map[string]string{"worktree_action": "cleanup"}); err == nil {
		t.Fatal("cleanup without chat accepted")
	}
}

// A model that gets a start call wrong learns every mistake and the values
// that would work from one error, as the calls below once failed five
// times in a row on "profile is required".
func TestStartErrorsNameEveryProblemAndTheValidProfiles(t *testing.T) {
	for _, tc := range []struct {
		args map[string]string
		want []string
	}{
		{map[string]string{"title": "CTF", "message": "Solve challenges 27 to 30"},
			[]string{"profile is required: one of execution, general, orchestrator, planning, standalone, voice", "put the child's task in objective; message is for queue"}},
		{map[string]string{"profile": "laya", "message": "Solve them"},
			[]string{`profile "laya" is not registered: use one of execution,`, "objective is required"}},
		{map[string]string{"profile": "compaction", "objective": "Summarize"},
			[]string{`profile "compaction" is not registered`}},
	} {
		_, err := (startTool{}).NormalizeArgs(tc.args)
		if err == nil {
			t.Fatalf("%v accepted", tc.args)
		}
		for _, want := range tc.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%v: error %q lacks %q", tc.args, err, want)
			}
		}
	}
	for _, kind := range []tools.ID{tools.Chats, tools.ChatStart} {
		var schema struct {
			Properties map[string]struct {
				Enum []string `json:"enum"`
			} `json:"properties"`
		}
		if err := json.Unmarshal([]byte(tools.Info(kind).Parameters), &schema); err != nil {
			t.Fatalf("%s schema: %v", kind, err)
		}
		if got := strings.Join(schema.Properties["profile"].Enum, ","); got != "execution,general,orchestrator,planning,standalone,voice" {
			t.Errorf("%s profile enum = %q", kind, got)
		}
	}
}
