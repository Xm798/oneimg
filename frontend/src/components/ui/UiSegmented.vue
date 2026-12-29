<script setup lang="ts">
import { RadioGroupItem, RadioGroupRoot } from 'reka-ui'

export interface SegmentedOption {
  value: string
  label?: string
  /** Remix Icon class, such as ri-sun-line. */
  icon?: string
  /** Accessible name and tooltip of an option without a label. */
  title?: string
}

defineProps<{
  options: SegmentedOption[]
  disabled?: boolean
}>()

const model = defineModel<string>()
</script>

<template>
  <!-- Requires an aria-label on the group. -->
  <RadioGroupRoot
    v-model="model"
    :disabled="disabled"
    orientation="horizontal"
    class="inline-flex gap-0.5 rounded-[10px] border border-oi-line bg-oi-panel p-[3px]"
  >
    <RadioGroupItem
      v-for="option in options"
      :key="option.value"
      :value="option.value"
      :title="option.title || option.label"
      :aria-label="option.label ? undefined : option.title"
      :class="[
        'inline-flex h-7 items-center justify-center gap-[5px] whitespace-nowrap rounded-[7px] text-[12.5px] font-[550] text-oi-muted transition-all duration-150',
        'hover:text-oi-ink focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-oi-ring disabled:opacity-50',
        'data-[state=checked]:bg-oi-raised data-[state=checked]:text-oi-ink data-[state=checked]:shadow-[var(--oi-shadow-sm),0_0_0_1px_var(--oi-line)]',
        option.label ? 'px-[11px]' : 'w-[30px] text-base',
      ]"
    >
      <i v-if="option.icon" :class="option.icon" aria-hidden="true" />
      <span v-if="option.label">{{ option.label }}</span>
    </RadioGroupItem>
  </RadioGroupRoot>
</template>
