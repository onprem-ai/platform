<script setup lang="ts">
import type { TabsListProps } from "reka-ui"
import type { HTMLAttributes } from "vue"
import { reactiveOmit } from "@vueuse/core"
import { TabsList } from "reka-ui"
import { cn } from "@/lib/utils"

const props = defineProps<TabsListProps & { class?: HTMLAttributes["class"] }>()

const delegatedProps = reactiveOmit(props, "class")
</script>

<template>
  <TabsList
    v-bind="delegatedProps"
    :class="cn(
      // The toolbar controls' look (the search box, the menu button): the card's
      // white with an input border and shadow, darker in the dark theme. The bar
      // itself has no hover; each tab has its own, and the open tab is muted.
      'inline-flex h-8 items-center justify-center rounded-md border border-input bg-card p-0.5 text-muted-foreground shadow-card dark:bg-background/40 dark:backdrop-blur-sm',
      props.class,
    )"
  >
    <slot />
  </TabsList>
</template>
