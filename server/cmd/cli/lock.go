package main

import (
	"encoding/json"
	"fmt"
	"os"
)

// readLock returns the lead agent's ID and the environment's ID from the
// claude-lock.json that `ant apply` writes.
func readLock(path string) (agentID, environmentID string, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", fmt.Errorf("读取 %s 失败，请先在项目根目录运行 ant apply：%w", path, err)
	}
	var lock struct {
		Resources map[string]struct {
			ID string `json:"id"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(data, &lock); err != nil {
		return "", "", fmt.Errorf("解析 %s 失败：%w", path, err)
	}
	const agentFile, environmentFile = "./agents/lead.md", "./environments/cloud.yaml"
	agentID, environmentID = lock.Resources[agentFile].ID, lock.Resources[environmentFile].ID
	if agentID == "" || environmentID == "" {
		return "", "", fmt.Errorf("%s 里缺少 %s 或 %s，请重新运行 ant apply", path, agentFile, environmentFile)
	}
	return agentID, environmentID, nil
}
