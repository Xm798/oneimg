<script setup lang="ts">
withDefaults(defineProps<{
  checked: boolean
  size?: 'sm' | 'md'
  as?: 'span' | 'button'
}>(), { size: 'md', as: 'span' })

const sizes = {
  sm: 'h-4 w-4 rounded-[5px] text-[11px]',
  md: 'h-[18px] w-[18px] rounded-md text-[13px]',
}
</script>

<template>
  <component
    :is="as"
    :class="[
      'grid flex-none place-items-center border-[1.5px]',
      sizes[size],
      checked ? 'border-oi-accent bg-oi-accent text-white' : 'border-oi-line-2 bg-oi-raised text-transparent',
    ]"
  ><i class="ri-check-line" aria-hidden="true" /></component>
</template>
