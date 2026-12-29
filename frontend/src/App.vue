<template>
  <component :is="layout" v-if="layout">
    <router-view v-slot="{ Component, route: currentRoute }">
      <transition name="route-view" mode="out-in">
        <component :is="Component" :key="currentRoute.name" class="route-view" />
      </transition>
    </router-view>
  </component>

  <UiToaster />
  <UiConfirmHost />
</template>

<script setup lang="ts">
import { computed, defineAsyncComponent } from 'vue'
import { useRoute } from 'vue-router'
import PublicLayout from '@/components/shell/PublicLayout.vue'
import '@/composables/useTheme'
// Loaded on demand to keep Reka UI out of the entry bundle. Calls to toast and confirm() made before then show up once the hosts have loaded.
const AppShell = defineAsyncComponent(() => import('@/components/shell/AppShell.vue'))
const UiToaster = defineAsyncComponent(() => import('@/components/ui/UiToaster.vue'))
const UiConfirmHost = defineAsyncComponent(() => import('@/components/ui/UiConfirmHost.vue'))

const route = useRoute()
// Nothing renders until the first navigation resolves; otherwise the app shell would flash before the login page.
const layout = computed(() => {
  if (!route.matched.length) return null
  return route.meta.public ? PublicLayout : AppShell
})
</script>
