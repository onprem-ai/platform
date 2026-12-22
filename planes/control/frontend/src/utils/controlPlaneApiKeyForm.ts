/**
 * What the two forms that make a control plane API key share: the create dialog of the
 * MCP access page and the agent access confirm page. Both draw the same scope picker
 * (`ControlPlaneApiKeyScopePicker.vue`) and the same "Works from" field
 * (`AllowedSourceRangesField.vue`), and both turn what the person chose into the
 * create request's `scopes` and `allowed_source_ranges` with the functions here.
 *
 * Nothing here checks a value: the control plane validates the request and its refusal
 * is what the person reads.
 */
import {
  KEY_SCOPE_ALL_OF_ACCOUNT,
  type PrivilegedScopeChoice,
} from '@/utils/controlPlaneApiKeyCommands'

/** The three choices of "May do". `read-only` and `chosen` both send the ticked
 * permissions; `read-only` says the ticks are still exactly the ones that choice set. */
export type ControlPlaneApiKeyScopeChoice = 'all-of-account' | 'read-only' | 'chosen'

/** What the person chose in the scope picker. */
export interface ControlPlaneApiKeyScopeSelection {
  choice: ControlPlaneApiKeyScopeChoice
  /** The ticked ordinary permissions; sent unless the choice is `all-of-account`. */
  chosenPermissions: string[]
  /** The ticked privileged permissions; sent beside every choice. */
  chosenPrivilegedPermissions: string[]
}

/** What a new key of the signed-in account may be given, as the key list answers it. */
export interface ControlPlaneApiKeyScopeChoices {
  permission_scope_choices: string[]
  privileged_scope_choices: PrivilegedScopeChoice[]
  read_only_scope_choices: string[]
}

/** The selection both forms start with: everything the roles allow, nothing privileged. */
export function allOfAccountScopeSelection(): ControlPlaneApiKeyScopeSelection {
  return { choice: 'all-of-account', chosenPermissions: [], chosenPrivilegedPermissions: [] }
}

/** The create request's `scopes` for a selection. */
export function scopesOfSelection(selection: ControlPlaneApiKeyScopeSelection): string[] {
  return [
    ...(selection.choice === 'all-of-account'
      ? [KEY_SCOPE_ALL_OF_ACCOUNT]
      : selection.chosenPermissions),
    ...selection.chosenPrivilegedPermissions,
  ]
}

/** The create request's `allowed_source_ranges` for the text of a "Works from" field:
 * its entries, one per line or separated by commas, as typed; null for an empty field,
 * which means any address. */
export function allowedSourceRangesOfText(text: string): string[] | null {
  const entries = text
    .split(/[\n,]/)
    .map((entry) => entry.trim())
    .filter((entry) => entry !== '')
  return entries.length === 0 ? null : entries
}
