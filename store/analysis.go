package store

import (
	"context"
	"strings"
	"time"

	"gorm.io/gorm"
)

// AnalysisJob keeps the immutable, credential-free request and its result.
// List and monitoring reads omit these potentially large columns.
type AnalysisJob struct {
	ID         uint       `gorm:"primaryKey" json:"-"`
	JobID      string     `gorm:"uniqueIndex;not null" json:"job_id"`
	Kind       string     `gorm:"index;not null" json:"kind"`
	ParentID   string     `json:"parent_id"`
	OwnerID    uint       `gorm:"index;not null" json:"owner_id"`
	SourceName string     `json:"source_name"`
	TargetName string     `json:"target_name"`
	SourceType string     `json:"source_type"`
	TargetType string     `json:"target_type"`
	Endpoints  string     `json:"-"`
	Status     string     `gorm:"index;not null" json:"status"`
	Stage      string     `json:"stage"`
	Done       int        `json:"done"`
	Total      int        `json:"total"`
	Outcome    string     `json:"outcome"`
	Summary    string     `json:"summary"`
	CreatedAt  time.Time  `json:"created_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	ConfigJSON string     `gorm:"type:text" json:"-"`
	ReportJSON string     `gorm:"type:text" json:"-"`
}

func CreateAnalysisJob(job *AnalysisJob) error {
	return sensitiveWrite(DB).Create(job).Error
}

// UpdateRunningAnalysis keeps the result and terminal state atomic. The
// report can contain business values, so log only the SQL placeholders.
func UpdateRunningAnalysis(id string, fields map[string]any) error {
	return sensitiveWrite(DB).Model(&AnalysisJob{}).Where("job_id = ? AND status = ?", id, "running").Updates(fields).Error
}

func analysisScope(kind string, owner uint, admin bool) *gorm.DB {
	q := DB.Model(&AnalysisJob{}).Where("kind = ?", kind)
	if !admin {
		q = q.Where("owner_id = ?", owner)
	}
	return q
}

func GetAnalysisJob(kind, id string, owner uint, admin bool) (*AnalysisJob, error) {
	var j AnalysisJob
	err := analysisScope(kind, owner, admin).Where("job_id = ?", id).First(&j).Error
	return &j, err
}

// AnalysisJobLink keeps the reports and saved configurations out of ancestry
// lookups. Fetch a selected report through GetAnalysisJob with the same scope.
type AnalysisJobLink struct {
	ParentID  string
	Status    string
	HasReport bool
}

func GetAnalysisJobLink(ctx context.Context, kind, id string, owner uint, admin bool) (AnalysisJobLink, error) {
	var link AnalysisJobLink
	err := analysisScope(kind, owner, admin).WithContext(ctx).
		Select("parent_id, status, report_json IS NOT NULL AND report_json <> '' AS has_report").
		Where("job_id = ?", id).Take(&link).Error
	return link, err
}

func QueryAnalysisJobs(kind string, owner uint, admin bool, f JobListFilter) (PageResult[AnalysisJob], error) {
	out := PageResult[AnalysisJob]{Items: []AnalysisJob{}, Page: f.Page, PageSize: f.PageSize}
	q := analysisScope(kind, owner, admin)
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	if f.Keyword != "" {
		search := strings.ToLower(f.Keyword)
		q = q.Where("(instr(lower(job_id), ?) > 0 OR instr(lower(source_name), ?) > 0 OR instr(lower(target_name), ?) > 0)", search, search, search)
	}
	if err := q.Count(&out.Total).Error; err != nil {
		return out, err
	}
	err := q.Omit("ConfigJSON", "ReportJSON", "Endpoints").Order("id desc").Limit(f.PageSize).Offset((f.Page - 1) * f.PageSize).Find(&out.Items).Error
	return out, err
}

func InterruptAnalyses() error {
	return DB.Model(&AnalysisJob{}).Where("status = ?", "running").Updates(map[string]any{
		"status": "interrupted", "outcome": "incomplete", "summary": "服务已重启，任务中断，请重新执行", "finished_at": time.Now(),
	}).Error
}
