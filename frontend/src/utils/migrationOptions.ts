import type { CharLengthOptions } from '@/api/migration'

const PG_OWNER_DEFAULT_TYPES = new Set([
  'postgres', 'gaussdb', 'seabox', 'highgo', 'vastbase', 'gbase', 'kingbase',
])

// Apply only when the target connection changes, not when its schema changes:
// a user's explicit owner choice must survive schema selection and submission.
export function applyTargetMigrationDefaults(
  state: { lowerCaseNames: boolean; changeOwner: boolean; distributed?: boolean; charInLength?: boolean; useNvarchar2?: boolean },
  targetType?: string,
) {
  state.lowerCaseNames = targetType !== 'gbase8a' && targetType !== 'dameng' && targetType !== 'oscar' && targetType !== 'oracle'
  state.changeOwner = PG_OWNER_DEFAULT_TYPES.has(targetType ?? '')
  if (targetType === 'sqlserver' || targetType === 'xugu' || targetType === 'gbase8a') {
    if ('charInLength' in state) state.charInLength = false
    if ('useNvarchar2' in state) state.useNvarchar2 = false
  }
  if ((targetType === 'oscar' || targetType === 'oracle' || targetType === 'sqlserver' || targetType === 'xugu' || targetType === 'gbase8a') && 'distributed' in state) state.distributed = false
}

export function defaultBatchOwnerOptions() {
  return { change_owner: true, oscar_change_owner: false }
}

// Keep the text as entered so e.g. 1.25 is rejected, not rounded by the input.
export function charLengthOptions(multiplier: string, scaleFixedChar: boolean, disabled: boolean): CharLengthOptions | null {
  if (disabled) return {}
  const raw = multiplier.trim()
  const value = Number(raw)
  if (!/^\d+(?:\.\d)?$/.test(raw) || value < 1 || value > 10) return null
  return { char_length_multiplier: value, scale_fixed_char: value > 1 && scaleFixedChar }
}
