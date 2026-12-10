package datamigrate

import (
	"context"
	"slices"
	"strings"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
)

type compatibilityRoutineInventory struct {
	names        target.CompatibilityRoutineNames
	functionErr  error
	procedureErr error
}

func (m *Migrator) readCompatibilityRoutineInventory(ctx context.Context) compatibilityRoutineInventory {
	if m.isMySQLXugu() && m.xuguRoutineInventory != nil {
		return *m.xuguRoutineInventory
	}
	var inventory compatibilityRoutineInventory
	if ctx.Err() != nil {
		return inventory
	}
	inventory.names.Functions, inventory.functionErr = source.ListFunctionNames(ctx, m.reader)
	if reader, ok := m.reader.(interface {
		ListProcedureNames(context.Context) ([]string, error)
	}); ok && ctx.Err() == nil {
		inventory.names.Procedures, inventory.procedureErr = reader.ListProcedureNames(ctx)
		if inventory.procedureErr != nil {
			inventory.names.Procedures = nil
		}
	}
	if m.isMySQLXugu() {
		// View repair prepares definitions before target routine installation.
		// Keep the same source inventory for both phases, including failures.
		m.xuguRoutineInventory = &inventory
	}
	return inventory
}

func (m *Migrator) mySQLXuguViewFunctionName(ctx context.Context, schema, name string) (string, bool) {
	if m.cfg.TargetSchema == "" || (schema != "" && schema != m.dmSourceSchema) {
		return "", false
	}
	canonical, ok := target.XuguCompatibilityFunctionName(name)
	if !ok {
		return "", false
	}
	inventory := m.readCompatibilityRoutineInventory(ctx)
	if !slices.ContainsFunc(inventory.names.Functions, func(sourceName string) bool {
		return strings.EqualFold(sourceName, name)
	}) {
		return "", false
	}
	return m.writer.Dialect().QualifyTable(m.cfg.TargetSchema, canonical), true
}
