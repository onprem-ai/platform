<!-- src/components/ControlPlaneApiKeyScopePicker.vue -->
<template>
  <div class="flex flex-col gap-3">
    <!-- What the key may do: within the account's roles, never more. Three presets
         and the custom choice, by their labels alone: what each gives the key is
         behind the info icon beside the legend, and the permissions themselves are
         one step away, below. -->
    <fieldset class="flex flex-col gap-2 text-sm" data-testid="control-plane-api-key-scope-choices">
      <legend class="mb-1 flex items-center gap-1">
        Permission scope:
        <InfoHint
          :text="MAY_DO_EXPLANATION"
          label="About Permission scope"
          data-testid="control-plane-api-key-scope-choices-info"
        />
      </legend>
      <label class="flex items-start gap-2">
        <input
          type="radio"
          class="mt-1"
          :name="radioGroupName"
          value="same-as-user"
          :checked="modelValue.choice === 'same-as-user'"
          :disabled="disabled || choices === null"
          data-testid="control-plane-api-key-scope-same-as-user"
          @change="chooseSameAsUser"
        />
        <span>Same scope as you</span>
      </label>
      <label class="flex items-start gap-2">
        <input
          type="radio"
          class="mt-1"
          :name="radioGroupName"
          value="all-of-account"
          :checked="modelValue.choice === 'all-of-account'"
          :disabled="disabled"
          data-testid="control-plane-api-key-scope-all"
          @change="chooseAllOfAccount"
        />
        <span>Same scope as you, without privileged permissions</span>
      </label>
      <label class="flex items-start gap-2">
        <input
          type="radio"
          class="mt-1"
          :name="radioGroupName"
          value="read-only"
          :checked="modelValue.choice === 'read-only'"
          :disabled="disabled || choices === null"
          data-testid="control-plane-api-key-scope-read-only"
          @change="chooseReadOnly"
        />
        <span>Read only</span>
      </label>
      <label class="flex items-start gap-2">
        <input
          type="radio"
          class="mt-1"
          :name="radioGroupName"
          value="chosen"
          :checked="modelValue.choice === 'chosen'"
          :disabled="disabled || choices === null"
          data-testid="control-plane-api-key-scope-chosen"
          @change="chooseChosen"
        />
        <span>Custom scope</span>
      </label>
    </fieldset>

    <!-- The disclosure of the permissions, and beside it the selection in one line.
         Both are always drawn; the part they open is closed until the person opens it
         or chooses "Custom scope". -->
    <div class="flex flex-wrap items-center gap-2 text-sm">
      <Button
        type="button"
        variant="outline"
        size="xs"
        :aria-expanded="permissionsOpen"
        :aria-controls="permissionsRegionId"
        data-testid="control-plane-api-key-scope-permissions-toggle"
        @click="permissionsOpen = !permissionsOpen"
      >
        <ChevronDown v-if="permissionsOpen" aria-hidden="true" />
        <ChevronRight v-else aria-hidden="true" />
        {{ permissionsOpen ? 'Hide permissions' : 'Show permissions' }}
      </Button>
      <span class="text-xs text-muted-foreground" data-testid="control-plane-api-key-scope-summary">
        <Loader2
          v-if="choices === null && !choicesFailed"
          class="inline h-3 w-3 animate-spin"
          aria-label="Loading"
        />
        <span v-else-if="choices === null" :title="CHOICES_FAILED_REASON">N/A</span>
        <template v-else>{{ tickedPermissions.length }} of {{ choices.permission_scope_choices.length }} permissions,
          {{ tickedPrivilegedPermissions.length }} of {{ choices.privileged_scope_choices.length }} privileged</template>
      </span>
    </div>

    <div
      v-show="permissionsOpen"
      :id="permissionsRegionId"
      class="flex flex-col gap-4"
      data-testid="control-plane-api-key-scope-permissions"
    >
      <!-- One filter for both permission lists below: a ticked permission the filter
           hides stays ticked, and the line under the field counts them. -->
      <label class="flex flex-col gap-1 text-sm">
        Filter permissions
        <Input
          v-model="scopeFilter"
          type="search"
          placeholder="prometheus"
          data-testid="control-plane-api-key-scope-filter"
          :disabled="disabled"
          @keydown.enter.prevent
        />
        <span
          v-if="hiddenChosenScopeCount > 0"
          class="text-xs text-muted-foreground"
          data-testid="control-plane-api-key-scope-filter-hidden-chosen"
        >{{ hiddenChosenScopeCount }} ticked
          {{ hiddenChosenScopeCount === 1 ? 'permission is' : 'permissions are' }}
          hidden by the filter and stay chosen.</span>
      </label>
      <!-- The permissions offered are the signed-in account's own, as the control
           plane answered them, ordinary and privileged apart. The ticks show what the
           choice above gives the key; changing one makes the choice "Custom scope". -->
      <fieldset class="flex flex-col gap-2 text-sm" data-testid="control-plane-api-key-scopes">
        <legend class="mb-1 flex items-center gap-1">
          Permissions
          <InfoHint
            :text="PERMISSIONS_EXPLANATION"
            label="About Permissions"
            data-testid="control-plane-api-key-scopes-info"
          />
        </legend>
        <!-- Both always drawn: they tick or clear the permissions the filter shows,
             and one with nothing to do is disabled. -->
        <div class="flex items-center gap-2">
          <Button
            type="button"
            variant="outline"
            size="xs"
            :disabled="!canSelectShownPermissions"
            :aria-label="`Select all ${shownWords}permissions`"
            data-testid="control-plane-api-key-scopes-select-all"
            @click="selectAllShownPermissions"
          >Select all{{ shownSuffix }}</Button>
          <Button
            type="button"
            variant="outline"
            size="xs"
            :disabled="!canUnselectShownPermissions"
            :aria-label="`Unselect all ${shownWords}permissions`"
            data-testid="control-plane-api-key-scopes-unselect-all"
            @click="unselectAllShownPermissions"
          >Unselect all{{ shownSuffix }}</Button>
        </div>
        <div class="grid max-h-40 grid-cols-2 gap-x-3 gap-y-1 overflow-y-auto rounded-md border p-2 text-xs">
          <span
            v-if="choices === null && !choicesFailed"
            class="col-span-2"
            data-testid="control-plane-api-key-scopes-loading"
          ><Loader2 class="h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading" /></span>
          <span
            v-else-if="choices === null"
            class="col-span-2 text-muted-foreground"
            :title="CHOICES_FAILED_REASON"
            data-testid="control-plane-api-key-scopes-not-answered"
          >N/A</span>
          <template v-else>
            <label
              v-for="permission in filteredPermissionScopeChoices"
              :key="permission"
              class="flex items-center gap-1.5 font-mono"
            >
              <input
                type="checkbox"
                :value="permission"
                :checked="tickedPermissions.includes(permission)"
                :disabled="disabled"
                :data-testid="`control-plane-api-key-scope-${permission}`"
                @change="togglePermission(permission, $event)"
              />
              {{ permission }}
            </label>
            <span
              v-if="filteredPermissionScopeChoices.length === 0"
              class="col-span-2 text-muted-foreground"
              data-testid="control-plane-api-key-scopes-no-match"
            >No permission matches "{{ scopeFilter.trim() }}".</span>
          </template>
        </div>
      </fieldset>
      <!-- The privileged permissions: part of "Same scope as you" only, otherwise
           ticked one by one. Always drawn; with none to offer, the absence marker
           says why. -->
      <fieldset class="flex flex-col gap-2 text-sm" data-testid="control-plane-api-key-privileged-scopes">
        <legend class="mb-1 flex items-center gap-1">
          Privileged permissions
          <InfoHint
            :text="PRIVILEGED_PERMISSIONS_EXPLANATION"
            label="About Privileged permissions"
            data-testid="control-plane-api-key-privileged-scopes-info"
          />
        </legend>
        <!-- Both always drawn: they tick or clear the permissions the filter shows,
             and one with nothing to do is disabled. -->
        <div class="flex items-center gap-2">
          <Button
            type="button"
            variant="outline"
            size="xs"
            :disabled="!canSelectShownPrivilegedPermissions"
            :aria-label="`Select all ${shownWords}privileged permissions`"
            data-testid="control-plane-api-key-privileged-scopes-select-all"
            @click="selectAllShownPrivilegedPermissions"
          >Select all{{ shownSuffix }}</Button>
          <Button
            type="button"
            variant="outline"
            size="xs"
            :disabled="!canUnselectShownPrivilegedPermissions"
            :aria-label="`Unselect all ${shownWords}privileged permissions`"
            data-testid="control-plane-api-key-privileged-scopes-unselect-all"
            @click="unselectAllShownPrivilegedPermissions"
          >Unselect all{{ shownSuffix }}</Button>
        </div>
        <div class="flex max-h-40 flex-col gap-1 overflow-y-auto rounded-md border p-2 text-xs">
          <span
            v-if="choices === null && !choicesFailed"
            data-testid="control-plane-api-key-privileged-scopes-loading"
          ><Loader2 class="h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading" /></span>
          <span
            v-else-if="choices === null"
            class="text-muted-foreground"
            :title="CHOICES_FAILED_REASON"
            data-testid="control-plane-api-key-privileged-scopes-not-answered"
          >N/A</span>
          <template v-else>
            <label
              v-for="choice in filteredPrivilegedScopeChoices"
              :key="choice.permission"
              class="flex items-start gap-1.5"
            >
              <input
                type="checkbox"
                class="mt-0.5"
                :value="choice.permission"
                :checked="tickedPrivilegedPermissions.includes(choice.permission)"
                :disabled="disabled"
                :data-testid="`control-plane-api-key-privileged-scope-${choice.permission}`"
                @change="togglePrivilegedPermission(choice.permission, $event)"
              />
              <span>
                <span class="font-mono">{{ choice.permission }}</span>
                <span class="text-muted-foreground">: {{ choice.description }}</span>
              </span>
            </label>
            <span
              v-if="choices.privileged_scope_choices.length === 0"
              class="text-muted-foreground"
              data-testid="control-plane-api-key-privileged-scopes-none"
            >Your roles hold no privileged permission.</span>
            <span
              v-else-if="filteredPrivilegedScopeChoices.length === 0"
              class="text-muted-foreground"
              data-testid="control-plane-api-key-privileged-scopes-no-match"
            >No privileged permission matches "{{ scopeFilter.trim() }}".</span>
          </template>
        </div>
      </fieldset>
    </div>
  </div>
</template>

<script setup lang="ts">
/**
 * What a new control plane API key may do. Shared by the create dialog of the MCP
 * access page and the agent access confirm page.
 *
 * "Permission scope" has four choices: "Same scope as you" (everything the account's roles
 * allow and every privileged permission the account holds), "Same scope as you,
 * without privileged permissions", "Read only" (the control plane's
 * `read_only_scope_choices`) and "Custom scope" (the permissions ticked).
 *
 * The permissions are one step away: a part that "Show permissions" opens, closed at
 * first, and opened by "Custom scope". It holds one filter and the account's two
 * lists, ordinary and privileged, each with "Select all" and "Unselect all", which
 * act on the permissions the filter shows. The ticks always show what the choice
 * gives the key. A changed tick under one of the first three choices makes the choice
 * "Custom scope", starting from the ticks that were shown. The line beside the button
 * counts the ticks, also while the part is closed.
 *
 * The lists are the signed-in account's own, as the key list answered them
 * (`choices`); null means not answered yet (a spinner), or, with `choicesFailed`, that
 * the read failed (the absence marker). Only "Same scope as you, without privileged
 * permissions" needs no list, so the other three cannot be chosen before the answer;
 * one of them that the parent starts with is drawn selected all the same.
 *
 * The selection lives in the parent (`v-model`); `scopesOfSelection`
 * (`utils/controlPlaneApiKeyForm.ts`) turns it into the create request's `scopes`.
 */
import { computed, ref, useId, watch } from 'vue'
import { ChevronDown, ChevronRight, Loader2 } from 'lucide-vue-next'

import InfoHint from '@/components/InfoHint.vue'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import type {
  ControlPlaneApiKeyScopeChoices,
  ControlPlaneApiKeyScopeSelection,
} from '@/utils/controlPlaneApiKeyForm'

const props = withDefaults(
  defineProps<{
    modelValue: ControlPlaneApiKeyScopeSelection
    /** What the account may give a key; null until the control plane answered. */
    choices: ControlPlaneApiKeyScopeChoices | null
    /** True when the read of `choices` failed: the lists show the absence marker. */
    choicesFailed?: boolean
    /** Draws every control disabled; the parent shows the reason. */
    disabled?: boolean
  }>(),
  { choicesFailed: false, disabled: false },
)

const emit = defineEmits<{
  (event: 'update:modelValue', selection: ControlPlaneApiKeyScopeSelection): void
}>()

/** What the info icons beside the three legends open. */
const MAY_DO_EXPLANATION =
  'Same scope as you: everything your roles allow, and the privileged permissions you '
  + 'hold (creating keys, showing stored secrets, managing accounts).\n'
  + 'Same scope as you, without privileged permissions: everything your roles allow, '
  + 'nothing privileged.\n'
  + 'Read only: every permission that only reads, nothing privileged.\n'
  + 'Custom scope: only the permissions you tick under Show permissions.\n'
  + 'A key never does more than your roles allow.'
const PERMISSIONS_EXPLANATION =
  'A key never does more than your roles allow. A key for a program that only reads is '
  + 'safer with only the reads it needs.'
const PRIVILEGED_PERMISSIONS_EXPLANATION =
  'A key reaches these only with "Same scope as you", or when they are ticked here. A key '
  + 'that leaks with them can create keys, show stored secrets or change accounts: give '
  + 'them only to a key that needs them.'

const CHOICES_FAILED_REASON =
  'The control plane did not answer which permissions your account holds.'

const pickerId = useId()
const radioGroupName = `control-plane-api-key-scope-choice-${pickerId}`
const permissionsRegionId = `control-plane-api-key-scope-permissions-${pickerId}`

/** Whether the part with the filter and the two lists is open. "Custom scope" opens
 * it; the button opens and closes it under any choice. */
const permissionsOpen = ref(false)
watch(
  () => props.modelValue.choice,
  (choice) => {
    if (choice === 'chosen') permissionsOpen.value = true
  },
  { immediate: true },
)

const allPermissions = computed(() => props.choices?.permission_scope_choices ?? [])
const allPrivilegedPermissions = computed(() =>
  (props.choices?.privileged_scope_choices ?? []).map((choice) => choice.permission),
)

/** The ordinary permissions the choice gives the key: all of them for the two "Same
 * scope as you" choices, read from the list itself (the selection a form starts with
 * was made before the list arrived), otherwise the ticked ones. */
const tickedPermissions = computed(() =>
  props.modelValue.choice === 'same-as-user' || props.modelValue.choice === 'all-of-account'
    ? allPermissions.value
    : props.modelValue.chosenPermissions,
)
/** The privileged permissions the choice gives the key. */
const tickedPrivilegedPermissions = computed(() => {
  if (props.modelValue.choice === 'same-as-user') return allPrivilegedPermissions.value
  if (props.modelValue.choice === 'all-of-account') return []
  return props.modelValue.chosenPrivilegedPermissions
})

/** Narrows both permission lists: a permission whose name holds the text, a
 * privileged one also when its description does; case is ignored. */
const scopeFilter = ref('')
const scopeFilterText = computed(() => scopeFilter.value.trim().toLowerCase())

const filteredPermissionScopeChoices = computed(() =>
  allPermissions.value.filter((permission) =>
    permission.toLowerCase().includes(scopeFilterText.value),
  ),
)
const filteredPrivilegedScopeChoices = computed(() =>
  (props.choices?.privileged_scope_choices ?? []).filter(
    (choice) =>
      choice.permission.toLowerCase().includes(scopeFilterText.value)
      || choice.description.toLowerCase().includes(scopeFilterText.value),
  ),
)
const shownPrivilegedPermissions = computed(() =>
  filteredPrivilegedScopeChoices.value.map((choice) => choice.permission),
)

/** Ticked permissions the filter hides: they stay part of the key. */
const hiddenChosenScopeCount = computed(() => {
  const shown = new Set([...filteredPermissionScopeChoices.value, ...shownPrivilegedPermissions.value])
  return [...tickedPermissions.value, ...tickedPrivilegedPermissions.value].filter(
    (permission) => !shown.has(permission),
  ).length
})

/** With a filter, the two buttons of a list say that they act on what is shown. */
const shownSuffix = computed(() => (scopeFilterText.value === '' ? '' : ' shown'))
const shownWords = computed(() => (scopeFilterText.value === '' ? '' : 'shown '))

function someAreNot(shown: string[], ticked: string[]): boolean {
  return shown.some((permission) => !ticked.includes(permission))
}
function someAre(shown: string[], ticked: string[]): boolean {
  return shown.some((permission) => ticked.includes(permission))
}

const canSelectShownPermissions = computed(
  () => !props.disabled && someAreNot(filteredPermissionScopeChoices.value, tickedPermissions.value),
)
const canUnselectShownPermissions = computed(
  () => !props.disabled && someAre(filteredPermissionScopeChoices.value, tickedPermissions.value),
)
const canSelectShownPrivilegedPermissions = computed(
  () =>
    !props.disabled
    && someAreNot(shownPrivilegedPermissions.value, tickedPrivilegedPermissions.value),
)
const canUnselectShownPrivilegedPermissions = computed(
  () =>
    !props.disabled && someAre(shownPrivilegedPermissions.value, tickedPrivilegedPermissions.value),
)

/** `ticked` with every shown permission added, in the order they were ticked. */
function withShown(ticked: string[], shown: string[]): string[] {
  return [...ticked, ...shown.filter((permission) => !ticked.includes(permission))]
}
function withoutShown(ticked: string[], shown: string[]): string[] {
  return ticked.filter((permission) => !shown.includes(permission))
}
function withOrWithout(permissions: string[], permission: string, ticked: boolean): string[] {
  const others = permissions.filter((each) => each !== permission)
  return ticked ? [...others, permission] : others
}

/** "Custom scope" with these ticks: what every changed tick answers, whatever the
 * choice was, starting from the ticks that were shown. */
function emitCustom(permissions: string[], privilegedPermissions: string[]): void {
  emit('update:modelValue', {
    choice: 'chosen',
    chosenPermissions: [...permissions],
    chosenPrivilegedPermissions: [...privilegedPermissions],
  })
}

function selectAllShownPermissions(): void {
  emitCustom(
    withShown(tickedPermissions.value, filteredPermissionScopeChoices.value),
    tickedPrivilegedPermissions.value,
  )
}

function unselectAllShownPermissions(): void {
  emitCustom(
    withoutShown(tickedPermissions.value, filteredPermissionScopeChoices.value),
    tickedPrivilegedPermissions.value,
  )
}

function selectAllShownPrivilegedPermissions(): void {
  emitCustom(
    tickedPermissions.value,
    withShown(tickedPrivilegedPermissions.value, shownPrivilegedPermissions.value),
  )
}

function unselectAllShownPrivilegedPermissions(): void {
  emitCustom(
    tickedPermissions.value,
    withoutShown(tickedPrivilegedPermissions.value, shownPrivilegedPermissions.value),
  )
}

function togglePermission(permission: string, event: Event): void {
  emitCustom(
    withOrWithout(tickedPermissions.value, permission, (event.target as HTMLInputElement).checked),
    tickedPrivilegedPermissions.value,
  )
}

function togglePrivilegedPermission(permission: string, event: Event): void {
  emitCustom(
    tickedPermissions.value,
    withOrWithout(
      tickedPrivilegedPermissions.value,
      permission,
      (event.target as HTMLInputElement).checked,
    ),
  )
}

/** Everything the roles allow and every privileged permission the account holds. */
function chooseSameAsUser(): void {
  if (props.choices === null) return
  emit('update:modelValue', {
    choice: 'same-as-user',
    chosenPermissions: [...allPermissions.value],
    chosenPrivilegedPermissions: [...allPrivilegedPermissions.value],
  })
}

/** Everything the roles allow and no privileged permission. Needs no list: the scope
 * sent is `all-of-account`. */
function chooseAllOfAccount(): void {
  emit('update:modelValue', {
    choice: 'all-of-account',
    chosenPermissions: [...allPermissions.value],
    chosenPrivilegedPermissions: [],
  })
}

/** Exactly the permissions the control plane names as read only. */
function chooseReadOnly(): void {
  if (props.choices === null) return
  emit('update:modelValue', {
    choice: 'read-only',
    chosenPermissions: [...props.choices.read_only_scope_choices],
    chosenPrivilegedPermissions: [],
  })
}

/** "Custom scope" chosen directly: the ticks that were shown stay. */
function chooseChosen(): void {
  if (props.choices === null) return
  emitCustom(tickedPermissions.value, tickedPrivilegedPermissions.value)
}
</script>
