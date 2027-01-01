package main

import (
	"encoding/json"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The same helpers as the blossom MCP server: handlers return an error
// result, never a Go error.

func parseArgs(raw json.RawMessage) (map[string]interface{}, *mcp.CallToolResult) {
	args := map[string]interface{}{}
	if len(raw) == 0 {
		return args, nil
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, errorResult("Invalid arguments: %v", err)
	}
	if args == nil {
		args = map[string]interface{}{}
	}
	return args, nil
}

func errorResult(format string, args ...interface{}) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(format, args...)}},
	}
}

func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

func jsonResult(data interface{}) *mcp.CallToolResult {
	bytes, _ := json.MarshalIndent(data, "", "  ")
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(bytes)}}}
}
