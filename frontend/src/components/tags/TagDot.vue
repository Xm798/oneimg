<script setup lang="ts">
import { tagColor } from '@/composables/useTags'

withDefaults(defineProps<{
  name?: string
  size?: 'sm' | 'md'
  /** Shows the name as a tooltip, for dots without a visible name next to them. */
  titled?: boolean
}>(), { name: '', size: 'md', titled: false })
</script>

<template>
  <span
    :class="['flex-none rounded-full', size === 'sm' ? 'h-1.5 w-1.5' : 'h-[7px] w-[7px]']"
    :style="{ background: tagColor(name) }"
    :title="titled ? name : undefined"
    :aria-hidden="titled ? undefined : true"
  />
</template>
