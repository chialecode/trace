package tasks

import (
	"context"
	"net/http"
	"strings"

	"github.com/chialecode/trace/internal/companionapi"
	"github.com/chialecode/trace/internal/companionclient"
)

// KeepLocalTask calls POST /api/v1/tasks/downloads/{id}/keep-local (protocol v1).
func KeepLocalTask(ctx context.Context, cli *companionclient.Client, taskID string) (companionapi.ActionResponse, error) {
	return runTaskManualAction(ctx, cli, taskID, companionapi.TaskActionKeepLocal)
}

// AcceptPartialTask calls POST /api/v1/tasks/downloads/{id}/accept-partial (protocol v1).
func AcceptPartialTask(ctx context.Context, cli *companionclient.Client, taskID string) (companionapi.ActionResponse, error) {
	return runTaskManualAction(ctx, cli, taskID, companionapi.TaskActionAcceptPartial)
}

// ExcludeTask calls POST /api/v1/tasks/downloads/{id}/exclude (protocol v1).
func ExcludeTask(ctx context.Context, cli *companionclient.Client, taskID string) (companionapi.ActionResponse, error) {
	return runTaskManualAction(ctx, cli, taskID, companionapi.TaskActionExclude)
}

// KeepLocalAllDegradedTasks calls POST /api/v1/tasks/downloads/keep-local-degraded (protocol v1).
func KeepLocalAllDegradedTasks(ctx context.Context, cli *companionclient.Client) (companionapi.ActionResponse, error) {
	if cli == nil {
		return companionapi.ActionResponse{}, &companionclient.Error{Kind: companionclient.KindUnreachable}
	}
	var resp companionapi.ActionResponse
	if err := cli.DoJSON(ctx, http.MethodPost, companionapi.PathTasksDownloadsKeepLocalDegraded, nil, &resp); err != nil {
		return companionapi.ActionResponse{}, err
	}
	return resp, nil
}

func runTaskManualAction(ctx context.Context, cli *companionclient.Client, taskID, action string) (companionapi.ActionResponse, error) {
	if cli == nil {
		return companionapi.ActionResponse{}, &companionclient.Error{Kind: companionclient.KindUnreachable}
	}
	id := strings.TrimSpace(taskID)
	if id == "" {
		return companionapi.ActionResponse{}, &companionclient.Error{Kind: companionclient.KindServerError, Message: "缺少任务编号"}
	}
	var resp companionapi.ActionResponse
	path := companionapi.DownloadTaskActionPath(id, action)
	if err := cli.DoJSON(ctx, http.MethodPost, path, nil, &resp); err != nil {
		return companionapi.ActionResponse{}, err
	}
	return resp, nil
}
