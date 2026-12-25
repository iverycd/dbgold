const POSTGRES_DATABASE_TYPES = new Set([
  'postgres', 'gaussdb', 'highgo', 'vastbase', 'gbase', 'seabox', 'kingbase',
])

export function isPostgresDatabase(dbType: string): boolean {
  return POSTGRES_DATABASE_TYPES.has(dbType)
}

export function isOracleToPostgresFamily(source?: string, target?: string): boolean {
  return source === 'oracle' && isPostgresDatabase(target ?? '')
}

export function isMySQLToPostgresFamily(source?: string, target?: string): boolean {
  return source === 'mysql' && isPostgresDatabase(target ?? '')
}

export function supportsDatabaseEditing(dbType: string): boolean {
  return dbType === 'mysql' || dbType === 'gbase8a' || dbType === 'sqlserver' || dbType === 'oscar' || dbType === 'mongodb' || isPostgresDatabase(dbType)
}
