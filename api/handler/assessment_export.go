package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"dbgold/datamigrate"
	"github.com/gin-gonic/gin"
)

type assessmentExportRequest struct {
	Mode    string `json:"mode"`
	Base    string `json:"base"`
	Status  string `json:"status"`
	Kind    string `json:"kind"`
	Keyword string `json:"keyword"`
}

func (r assessmentExportRequest) valid() bool {
	filtered := r.Status != "" || r.Kind != "" || strings.TrimSpace(r.Keyword) != ""
	switch r.Mode {
	case "comparison":
		return !filtered && (r.Base == "first" || r.Base == "previous")
	case "filtered":
		return filtered && r.Base == "" && (r.Status == "" || assessmentStatusLabels[r.Status] != "")
	default:
		return false
	}
}

// Keep the fields and matching semantics in sync with filterFindings in
// frontend/src/utils/assessment.ts. Pagination never restricts the download.
func (r assessmentExportRequest) filter(items []datamigrate.AssessmentFinding) []datamigrate.AssessmentFinding {
	q := strings.ToLower(strings.TrimSpace(r.Keyword))
	out := items[:0]
	for _, f := range items {
		if r.Status != "" && f.Status != r.Status || r.Kind != "" && f.Kind != r.Kind {
			continue
		}
		if q != "" {
			found := false
			for _, s := range []string{f.Name, f.Table, f.Column, f.Target, f.Reason, f.Suggestion, f.Group} {
				if strings.Contains(strings.ToLower(s), q) {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		out = append(out, f)
	}
	return out
}

func (m analysisModule) exportAssessment(c *gin.Context) {
	var req assessmentExportRequest
	dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<16))
	dec.DisallowUnknownFields()
	if c.Request.URL.RawQuery != "" || dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || !req.valid() {
		c.JSON(400, gin.H{"error": "请选择有效的筛选条件或复评基准"})
		return
	}
	j := m.owned(c)
	if j == nil {
		return
	}
	if j.Status != "done" || j.ReportJSON == "" {
		c.JSON(409, gin.H{"error": "尚无已完成的评估报告"})
		return
	}
	filename := "assessment-" + req.Mode + "-" + j.JobID
	if req.Mode == "comparison" {
		result := assessmentDiff(c, j, req.Base)
		if result == nil {
			return
		}
		if result.Baseline == nil {
			c.JSON(409, gin.H{"error": result.Message})
			return
		}
		f, err := comparisonExcel(result)
		sendAnalysisExcel(c, filename, f, err)
		return
	}

	var report datamigrate.AssessmentReport
	if json.Unmarshal([]byte(j.ReportJSON), &report) != nil {
		c.JSON(500, gin.H{"error": "无法读取评估报告"})
		return
	}
	report.Items = req.filter(report.Items)
	if len(report.Items) == 0 {
		c.JSON(409, gin.H{"error": "没有匹配的检查项，请调整筛选条件"})
		return
	}
	f, err := assessmentWorkbook(j, &report, &req)
	sendAnalysisExcel(c, filename, f, err)
}
