<template>
  <div class="flex flex-1 min-h-0 rounded-md border">
    <!-- Left: a deploy profile's directory as a file tree -->
    <div class="w-72 flex-shrink-0 border-r overflow-y-auto py-2" data-testid="deploy-profile-file-tree">
      <div v-if="loading" class="px-4 py-2">
        <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading the files" />
      </div>
      <TreeRoot
        v-else
        v-slot="{ flattenItems }"
        :items="nodes"
        :get-key="(node: DeployProfileFileNode) => node.path"
        :default-expanded="expandedPaths"
        :model-value="selectedNode"
        class="list-none select-none text-sm"
      >
        <TreeItem
          v-for="item in flattenItems"
          :key="item._id"
          v-slot="{ isExpanded }"
          v-bind="item.bind"
          :data-path="item.value.path"
          :title="item.value.viewable || item.value.kind === 'directory'
            ? item.value.path
            : `${item.value.path} cannot be displayed`"
          :style="{ paddingLeft: `${(item.level - 1) * 0.875 + 0.75}rem` }"
          class="flex items-center gap-1.5 py-1 pr-3 cursor-pointer outline-none hover:bg-accent focus-visible:ring-1 focus-visible:ring-ring data-[selected]:bg-accent data-[selected]:font-medium"
          :class="{ 'text-muted-foreground cursor-default': item.value.kind === 'file' && !item.value.viewable }"
          @select="onSelect($event, item.value)"
        >
          <template v-if="item.value.kind === 'directory'">
            <ChevronRight class="h-3.5 w-3.5 flex-shrink-0 transition-transform" :class="{ 'rotate-90': isExpanded }" />
            <FolderOpen v-if="isExpanded" class="h-4 w-4 flex-shrink-0 text-muted-foreground" />
            <Folder v-else class="h-4 w-4 flex-shrink-0 text-muted-foreground" />
          </template>
          <template v-else>
            <span class="w-3.5 flex-shrink-0" />
            <FileText class="h-4 w-4 flex-shrink-0 text-muted-foreground" />
          </template>
          <span class="truncate">{{ item.value.name }}</span>
          <!-- The operator's change, in the word the control plane answers. -->
          <span
            v-if="marks[item.value.path] !== undefined"
            class="ml-auto flex-shrink-0 rounded-full border border-amber-600/60 px-1.5 text-[10px] font-medium text-amber-800 dark:text-amber-300"
          >{{ marks[item.value.path] }}</span>
        </TreeItem>
      </TreeRoot>
    </div>

    <!-- Right: the selected file; its view fills the pane, a message keeps a margin. -->
    <div class="flex-1 min-w-0 flex flex-col" :class="contentReady && !contentLoading && !contentFailure ? '' : 'p-4'">
      <Loader2 v-if="contentLoading" class="h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading the file" />
      <ApiFailureMessage
        v-else-if="contentFailure"
        :failure="contentFailure"
        data-testid="deploy-profile-file-error"
        class="select-text whitespace-pre-wrap break-words text-sm text-destructive"
      />
      <slot v-else-if="contentReady" />
      <div v-else-if="!loading" class="text-sm text-muted-foreground">
        Select a file to view it.
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
/**
 * The files of a deploy profile: its directory as a tree on the left, the selected file
 * on the right. The page decides what the files are (a catalog's, or those a deploy ran)
 * and draws the selected one in the slot.
 */
import { computed } from 'vue'
import { TreeItem, TreeRoot } from 'reka-ui'
import type { TreeItemSelectEvent } from 'reka-ui'
import { ChevronRight, FileText, Folder, FolderOpen, Loader2 } from 'lucide-vue-next'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import { findFileNode, type DeployProfileFileNode } from '@/utils/deployProfileFileCommands'
import type { ApiFailure } from '@/utils/error'

const props = withDefaults(defineProps<{
  nodes: DeployProfileFileNode[]
  loading: boolean
  selectedPath: string | null
  /** The directories open at first; every other one starts collapsed. */
  expandedPaths: string[]
  contentLoading: boolean
  contentFailure: ApiFailure | null
  /** Whether the slot has a file to draw. */
  contentReady: boolean
  /** A word beside a file's name, by path, such as "edited". */
  marks?: Record<string, string>
}>(), { marks: () => ({}) })

const emit = defineEmits<{
  /** Another file was picked; `event.preventDefault()` keeps the one open. */
  select: [node: DeployProfileFileNode, event: Event]
}>()

const selectedNode = computed(() =>
  props.selectedPath === null ? undefined : findFileNode(props.nodes, props.selectedPath))

function onSelect(event: TreeItemSelectEvent<DeployProfileFileNode>, node: DeployProfileFileNode): void {
  // A directory only expands and collapses, and a file the view cannot display is
  // listed but never selected: neither replaces the file on the right.
  if (node.kind !== 'file' || !node.viewable) {
    event.preventDefault()
    return
  }
  if (node.path !== props.selectedPath) emit('select', node, event)
}
</script>
