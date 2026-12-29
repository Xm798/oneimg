<script setup lang="ts">
import UiButton from './UiButton.vue'

defineProps<{ message: string }>()
const emit = defineEmits<{ retry: [] }>()
</script>

<template>
  <div class="mb-4 flex flex-wrap items-center gap-3 rounded-oi border border-oi-line bg-oi-danger-soft px-4 py-3 text-[13px] text-oi-danger" role="alert">
    <i class="ri-error-warning-line" aria-hidden="true" />
    <span class="min-w-0 flex-1">{{ message }}</span>
    <UiButton size="sm" @click="emit('retry')">重试</UiButton>
  </div>
</template>
