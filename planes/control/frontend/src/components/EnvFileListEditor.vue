<!-- src/components/EnvFileListEditor.vue -->
<template>
  <div class="flex flex-col gap-1" :data-testid="testId">
    <ol v-if="envFileIds.length > 0" class="flex flex-col gap-1">
      <li
        v-for="(envFileId, position) in envFileIds"
        :key="envFileId"
        class="flex items-center gap-2 rounded-md border px-2 py-1 text-xs"
        :data-testid="`${testId}-entry-${position}`"
      >
        <span class="w-4 text-right text-muted-foreground">{{ position + 1 }}</span>
        <span class="min-w-0 flex-1 truncate font-mono">
          {{ envFilesById.get(envFileId)?.env_file_name ?? envFileId }}
        </span>
        <Button
          variant="ghost"
          size="xs"
          :disabled="disabled || position === 0"
          :aria-label="`Move ${envFilesById.get(envFileId)?.env_file_name} up`"
          @click="move(position, -1)"
        ><ArrowUp class="h-3 w-3" /></Button>
        <Button
          variant="ghost"
          size="xs"
          :disabled="disabled || position === envFileIds.length - 1"
          :aria-label="`Move ${envFilesById.get(envFileId)?.env_file_name} down`"
          @click="move(position, 1)"
        ><ArrowDown class="h-3 w-3" /></Button>
        <Button
          variant="ghost"
          size="xs"
          :disabled="disabled"
          :aria-label="`Detach ${envFilesById.get(envFileId)?.env_file_name}`"
          @click="detach(position)"
        ><X class="h-3 w-3" /></Button>
      </li>
    </ol>
    <select
      class="h-8 rounded-md border border-input bg-background px-2 text-xs text-foreground"
      aria-label="Attach an env file"
      :data-testid="`${testId}-attach`"
      :disabled="disabled || attachable.length === 0"
      :value="''"
      @change="attach($event.target as HTMLSelectElement)"
    >
      <option value="" disabled>
        {{ envFiles.length === 0
          ? 'No env files exist yet; create them under Configuration → Env files'
          : attachable.length === 0 ? 'Every env file is attached' : 'Attach an env file...' }}
      </option>
      <option
        v-for="envFile in attachable"
        :key="envFile.env_file_id"
        :value="envFile.env_file_id"
        :disabled="newestVersionIsDeleted(envFile)"
      >
        {{ envFile.env_file_name }}{{ newestVersionIsDeleted(envFile) ? ' (newest version deleted; save a new version first)' : '' }}
      </option>
    </select>
  </div>
</template>

<script setup lang="ts">
/**
 * One ordered list of env files: attach, detach, reorder. The order is the order: a
 * later file overrides an earlier one for the same variable. The hosting component
 * owns the list and the env files it chooses among, and passes the ids already taken
 * elsewhere (an env file is attached once per replica) so they are not offered here.
 */
import { computed } from 'vue'
import { ArrowDown, ArrowUp, X } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import {
  newestEnvFileVersion,
  type EnvFileView,
} from '@/utils/envFileCommands'

const props = withDefaults(
  defineProps<{
    envFileIds: string[]
    envFiles: EnvFileView[]
    /** Ids attached elsewhere for the same replica, never offered here. */
    unavailableEnvFileIds?: string[]
    disabled?: boolean
    testId: string
  }>(),
  { unavailableEnvFileIds: () => [], disabled: false },
)

const emit = defineEmits<{
  (event: 'update:envFileIds', envFileIds: string[]): void
}>()

const envFilesById = computed(
  () => new Map(props.envFiles.map((envFile) => [envFile.env_file_id, envFile])),
)

const attachable = computed(() =>
  props.envFiles.filter(
    (envFile) =>
      !props.envFileIds.includes(envFile.env_file_id)
      && !props.unavailableEnvFileIds.includes(envFile.env_file_id),
  ),
)

function newestVersionIsDeleted(envFile: EnvFileView): boolean {
  return newestEnvFileVersion(envFile)?.deleted_at != null
}

function attach(select: HTMLSelectElement): void {
  const envFileId = select.value
  select.value = ''
  if (envFileId === '') return
  emit('update:envFileIds', [...props.envFileIds, envFileId])
}

function detach(position: number): void {
  emit('update:envFileIds', props.envFileIds.filter((_, index) => index !== position))
}

function move(position: number, offset: -1 | 1): void {
  const envFileIds = [...props.envFileIds]
  const [moved] = envFileIds.splice(position, 1)
  envFileIds.splice(position + offset, 0, moved)
  emit('update:envFileIds', envFileIds)
}
</script>
