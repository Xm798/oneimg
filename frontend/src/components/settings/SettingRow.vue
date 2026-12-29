<script setup lang="ts">
withDefaults(defineProps<{
  title?: string
  description?: string
  /** Id of the labelled control. */
  for?: string
  /** Places the control below the description at every width. */
  stack?: boolean
  /** Dims the row and makes the control inert. */
  disabled?: boolean
  dirty?: boolean
  /** For narrow controls such as switches, which stay on the right below 900px too. */
  compact?: boolean
}>(), { stack: false, disabled: false, dirty: false, compact: false })
</script>

<template>
  <div
    :class="[
      'grid gap-2.5 px-4 py-3.5 min-[900px]:px-[18px] min-[900px]:py-4',
      stack ? 'grid-cols-1'
      : compact ? 'grid-cols-[minmax(0,1fr)_auto] items-center gap-4'
      : 'grid-cols-1 min-[900px]:grid-cols-[minmax(0,1fr)_minmax(200px,320px)] min-[900px]:items-center min-[900px]:gap-6',
    ]"
  >
    <div v-if="title || $slots.title">
      <component :is="$props.for ? 'label' : 'div'" :for="$props.for" :class="['flex items-center gap-1.5 text-[13.5px] font-[560] text-oi-ink', disabled && 'opacity-45']">
        <slot name="title">{{ title }}</slot>
        <span v-if="dirty" class="h-1.5 w-1.5 flex-none rounded-full bg-oi-warn" title="未保存" />
        <span v-if="dirty" class="sr-only">（未保存）</span>
      </component>
      <div v-if="description || $slots.description" class="mt-0.5 text-[12.5px] leading-normal text-oi-muted">
        <slot name="description">{{ description }}</slot>
      </div>
    </div>
    <div
      v-if="$slots.default"
      :class="[stack ? 'min-w-0' : 'flex min-w-0 min-[900px]:justify-end', disabled && 'pointer-events-none opacity-45']"
      :inert="disabled || undefined"
    >
      <slot />
    </div>
  </div>
</template>
