/**
 * What the two forms that make a control plane API key share: the create dialog of the
 * MCP access page and the agent access confirm page. Both draw the same scope picker
 * (`ControlPlaneApiKeyScopePicker.vue`) and the same "Allowed IPs" field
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

/** The four choices of "Permission scope":
 * - `same-as-user`: everything the account's roles allow and every privileged
 *   permission the account holds;
 * - `all-of-account`: everything the account's roles allow, no privileged permission;
 * - `read-only`: the permissions the control plane names as read only;
 * - `chosen`: the permissions ticked one by one.
 * The first three are presets: the scope picker turns a preset into `chosen` when a
 * tick is changed. */
export type ControlPlaneApiKeyScopeChoice =
  | 'same-as-user'
  | 'all-of-account'
  | 'read-only'
  | 'chosen'

/** What the person chose in the scope picker: the choice, and the ticked permissions
 * of both lists as the choice set them.
 *
 * `same-as-user` and `all-of-account` send the scope `all-of-account` in place of the
 * ordinary list, so `chosenPermissions` is not read for them (it is empty in the
 * selection a form starts with, which is made before the control plane answered the
 * lists; the picker draws every ordinary permission ticked for these two choices
 * from the lists themselves). `chosenPrivilegedPermissions` is sent beside every
 * choice: `same-as-user` holds every privileged permission of the account there,
 * `all-of-account` and `read-only` none. */
export interface ControlPlaneApiKeyScopeSelection {
  choice: ControlPlaneApiKeyScopeChoice
  chosenPermissions: string[]
  chosenPrivilegedPermissions: string[]
}

/** What a new key of the signed-in account may be given, as the key list answers it. */
export interface ControlPlaneApiKeyScopeChoices {
  permission_scope_choices: string[]
  privileged_scope_choices: PrivilegedScopeChoice[]
  read_only_scope_choices: string[]
}

/** The selection the create dialog starts with: everything the roles allow, nothing
 * privileged. */
export function allOfAccountScopeSelection(): ControlPlaneApiKeyScopeSelection {
  return { choice: 'all-of-account', chosenPermissions: [], chosenPrivilegedPermissions: [] }
}

/** The selection the agent access confirm page starts with: the account's own scope,
 * with every privileged permission it holds. `choices` is null before the control
 * plane answered the lists; the page calls this again with the answer, so the
 * selection then holds the privileged permissions that are sent. */
export function sameAsUserScopeSelection(
  choices: ControlPlaneApiKeyScopeChoices | null,
): ControlPlaneApiKeyScopeSelection {
  return {
    choice: 'same-as-user',
    chosenPermissions: [...(choices?.permission_scope_choices ?? [])],
    chosenPrivilegedPermissions: (choices?.privileged_scope_choices ?? []).map(
      (choice) => choice.permission,
    ),
  }
}

/** The create request's `scopes` for a selection. */
export function scopesOfSelection(selection: ControlPlaneApiKeyScopeSelection): string[] {
  const sendsAllOfAccount =
    selection.choice === 'same-as-user' || selection.choice === 'all-of-account'
  return [
    ...(sendsAllOfAccount ? [KEY_SCOPE_ALL_OF_ACCOUNT] : selection.chosenPermissions),
    ...selection.chosenPrivilegedPermissions,
  ]
}

/** The create request's `allowed_source_ranges` for the text of a "Allowed IPs" field:
 * its entries, one per line or separated by commas, as typed; null for an empty field,
 * which means any address. */
export function allowedSourceRangesOfText(text: string): string[] | null {
  const entries = text
    .split(/[\n,]/)
    .map((entry) => entry.trim())
    .filter((entry) => entry !== '')
  return entries.length === 0 ? null : entries
}
