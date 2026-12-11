package datamigrate

import (
	"context"
	"errors"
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
	if m.isXuguMigration() && m.xuguRoutineInventory != nil {
		return *m.xuguRoutineInventory
	}
	var inventory compatibilityRoutineInventory
	if ctx.Err() != nil {
		return inventory
	}
	if m.isPGXugu() {
		inventory = m.readPGXuguRoutineInventory(ctx)
		m.xuguRoutineInventory = &inventory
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

func (m *Migrator) readPGXuguRoutineInventory(ctx context.Context) (inventory compatibilityRoutineInventory) {
	reader, ok := pgXuguOriginalReader(m.reader).(interface {
		ListPGXuguRoutineNames(context.Context, string) ([]string, error)
	})
	if !ok {
		err := errors.New("源库缺少按类型读取 PG 例程清单的能力")
		inventory.functionErr, inventory.procedureErr = err, err
		return inventory
	}
	inventory.names.Functions, inventory.functionErr = reader.ListPGXuguRoutineNames(ctx, "function")
	if inventory.functionErr != nil {
		inventory.names.Functions = nil
	}
	if ctx.Err() != nil {
		return inventory
	}
	procedures, err := reader.ListPGXuguRoutineNames(ctx, "procedure")
	if err != nil {
		inventory.procedureErr = err
		return inventory
	}
	// PostgreSQL preset installation already uses this target name. Feed it
	// through the existing Xugu source selector, even when both names exist.
	inventory.names.Procedures = slices.Clone(procedures)
	for i, name := range inventory.names.Procedures {
		if strings.EqualFold(name, "getqingdanrcjgl_proc") {
			inventory.names.Procedures[i] = "getqingdanrcjgl"
		}
	}
	return inventory
}

func (m *Migrator) preparePGXuguCompatibilityFunctions(ctx context.Context, relations []string) error {
	names := make([]string, len(relations))
	for i, relation := range relations {
		names[i] = m.objName(relation)
	}
	return m.prepareCompatibilityFunctions(ctx, names...)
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
