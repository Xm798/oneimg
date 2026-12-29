<script setup lang="ts">
defineProps<{
  title: string
  description?: string
  /** Scroll target of the section navigation. */
  id?: string
}>()
</script>

<template>
  <section :id="id" class="mb-7 scroll-mt-5" :aria-labelledby="id ? `${id}-title` : undefined">
    <h2 :id="id ? `${id}-title` : undefined" class="mb-1 flex items-center gap-2.5 text-[15px] font-[640] text-oi-ink">
      {{ title }}<slot name="badge" />
      <span v-if="$slots.actions" class="ml-auto flex items-center gap-2"><slot name="actions" /></span>
    </h2>
    <p v-if="description || $slots.description" class="mb-3 text-[13px] text-oi-muted">
      <slot name="description">{{ description }}</slot>
    </p>
    <slot name="before" />
    <div class="divide-y divide-oi-line rounded-oi-lg border border-oi-line bg-oi-raised">
      <slot />
    </div>
  </section>
</template>
