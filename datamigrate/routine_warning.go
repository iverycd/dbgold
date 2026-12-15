package datamigrate

import (
	"fmt"
	"strings"

	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/target"
)

func isRoutineKind(kind string) bool {
	return kind == "function" || kind == "procedure"
}

type routineFailures struct {
	functions, procedures int
}

func (f *routineFailures) add(kind, stage string, diagnostic *failure.DriverError) bool {
	if !isRoutineKind(kind) || (stage != "create" && stage != "compile") {
		return false
	}
	if diagnostic != nil {
		state := diagnostic.SQLState
		if strings.HasPrefix(state, "08") || strings.HasPrefix(state, "28") || strings.HasPrefix(state, "57") || state == "40003" {
			return false
		}
	}
	if kind == "procedure" {
		f.procedures++
	} else {
		f.functions++
	}
	return true
}

func (f *routineFailures) category(kind string, c *CategoryReport) bool {
	if c == nil {
		return true
	}
	if c.TotalUnknown || c.Success+c.Failed != c.Total || c.Failed != len(c.Items) {
		return false
	}
	for _, item := range c.Items {
		if !f.add(kind, item.Stage, item.DriverError) {
			return false
		}
	}
	return true
}

func (f *routineFailures) compatibility(c *target.CompatibilityFunctionsReport) bool {
	if c == nil {
		return true
	}
	for _, extension := range c.Extensions {
		if extension.Status != "installed" && extension.Status != "reused" {
			return false
		}
	}
	failed := 0
	for _, item := range c.Items {
		if item.Status == "created" || item.Status == "reused" {
			continue
		}
		kind := item.Kind
		if kind == "" { // Built-in PG functions predate the kind field.
			kind = "function"
		}
		if item.Status != "failed" || !f.add(kind, item.Stage, item.DriverError) {
			return false
		}
		failed++
	}
	return failed == c.Failed && len(c.Items) == c.Total && c.Success+c.Failed == c.Total
}

// RoutineCreationWarning is only for finalizing ordinary table jobs. The
// original report, including HasFailures for execution and repair, stays intact.
func (r MigrationReport) RoutineCreationWarning(content string) string {
	if len(r.DataIssues) > 0 || r.MongoPreflight != nil {
		return ""
	}
	// Some modes retain inventory counts for the skipped phase.
	complete := func(c CategoryReport) bool { return !c.TotalUnknown && c.Total > 0 && c.Success == c.Total }
	if content != "data_only" && !complete(r.Tables) || content != "schema_only" && !complete(r.Data) {
		return ""
	}
	if r.Triggers.Total < 0 || r.TriggerMigrationEnabled && r.Triggers.Success < r.Triggers.Total {
		return ""
	}
	if a := r.TriggerAdaptation; a != nil && a.Failed+a.Blocked+a.Pending+a.Unknown > 0 {
		return ""
	}
	var failures routineFailures
	if !failures.category("function", r.Functions) || !failures.category("procedure", r.Procedures) || !failures.compatibility(r.CompatibilityFunctions) {
		return ""
	}
	// Remove only the accounted-for failures from this local copy, then use
	// the regular failure checks for every other part of the migration.
	r.Functions, r.Procedures, r.CompatibilityFunctions = nil, nil, nil
	if native := r.NativeSchema; native != nil {
		for _, category := range native.Categories {
			if !failures.category(category.Kind, &category.CategoryReport) {
				return ""
			}
		}
		for _, issue := range native.Verification {
			// A confirmed invalid routine is also in the native category above.
			if issue.Severity != "warning" && !nativeRoutineCompileIssue(issue) {
				return ""
			}
		}
		r.NativeSchema = &NativeSchemaReport{Preflight: native.Preflight}
	}
	if failures.functions+failures.procedures == 0 || r.HasFailures() {
		return ""
	}
	// OWNER and distribution errors can exist only in the repair manifest.
	// A data-only job may also have an unverified table with no DDL or error.
	if manifest := r.RepairManifest; manifest != nil {
		for i := range manifest.Objects {
			o := &manifest.Objects[i]
			if isRoutineKind(o.Kind) {
				continue
			}
			if o.DataStatus == "failed" || o.Status == "failed" || (o.Status == "unknown" || o.Status == "blocked") && o.Error != "" {
				return ""
			}
		}
	}
	var parts []string
	if failures.procedures > 0 {
		parts = append(parts, fmt.Sprintf("%d 个存储过程", failures.procedures))
	}
	if failures.functions > 0 {
		parts = append(parts, fmt.Sprintf("%d 个函数", failures.functions))
	}
	return strings.Join(parts, "、") + "创建失败"
}
