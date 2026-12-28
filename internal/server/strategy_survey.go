// strategy_survey.go — 战法基线排摸产物（strategy_survey.json）只读 HTTP 读面。
// 读路径严格只读：只在 researchDir/reports 下查找 strategy_survey.json，不扫描仓库工作树、
// 不执行任何回放/写库动作；缺失或 JSON 损坏按 fail-closed 返回明确错误，不返回空壳假数据。
package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

const strategySurveyMaxBytes = 64 << 20 // 64 MiB 防御性上限：排摸产物为只读报表，超限判损坏

// strategySurveyCandidates 返回候选产物路径（按优先级：数据目录根 / reports 根 / reports/* 子目录）。
func (s *Server) strategySurveyCandidates() []string {
	if strings.TrimSpace(s.researchDir) == "" {
		return nil
	}
	root := s.researchDir
	out := []string{
		filepath.Join(root, "strategy_survey.json"),
		filepath.Join(root, "reports", "strategy_survey.json"),
	}
	if matches, err := filepath.Glob(filepath.Join(root, "reports", "*", "strategy_survey.json")); err == nil {
		out = append(out, matches...)
	}
	return out
}

// findStrategySurvey 选取 mtime 最新的合法路径候选；仅返回路径，不读取内容。
func (s *Server) findStrategySurvey() (string, error) {
	var best string
	var bestMod int64
	for _, p := range s.strategySurveyCandidates() {
		st, err := os.Stat(p)
		if err != nil || st.IsDir() || st.Size() <= 0 {
			continue
		}
		if st.Size() > strategySurveyMaxBytes {
			return "", os.ErrInvalid
		}
		if best == "" || st.ModTime().UnixNano() > bestMod {
			best, bestMod = p, st.ModTime().UnixNano()
		}
	}
	if best == "" {
		return "", os.ErrNotExist
	}
	return best, nil
}

// handleStrategySurvey GET /api/research/strategy-survey：只读返回最近一份 strategy_survey.json。
// 权限与候选读面一致（research_approve）。缺失 404，损坏/超限 500，均不崩、不伪造。
func (s *Server) handleStrategySurvey(w http.ResponseWriter, r *http.Request) {
	p, err := s.findStrategySurvey()
	if err != nil {
		if os.IsNotExist(err) {
			writeError(w, 404, "尚未生成战法排摸产物（strategy_survey.json）")
			return
		}
		writeError(w, 500, "战法排摸产物不可读或超过大小上限")
		return
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		writeError(w, 500, "读取战法排摸产物失败")
		return
	}
	var art map[string]any
	if err := json.Unmarshal(raw, &art); err != nil || art == nil {
		writeError(w, 500, "战法排摸产物不是合法 JSON 对象")
		return
	}
	if _, ok := art["records"].([]any); !ok {
		writeError(w, 500, "战法排摸产物缺 records 数组")
		return
	}
	writeJSON(w, 200, art)
}
