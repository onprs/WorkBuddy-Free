<script setup lang="ts">
withDefaults(defineProps<{ name: string; size?: number }>(), { size: 18 })

const paths: Record<string, string> = {
  grid: 'M3 3h7v7H3z M14 3h7v7h-7z M3 14h7v7H3z M14 14h7v7h-7z',
  users: 'M16 21v-2a4 4 0 0 0-4-4H6a4 4 0 0 0-4 4v2 M22 21v-2a4 4 0 0 0-3-3.87 M9 11a4 4 0 1 0 0-8 4 4 0 0 0 0 8 M16 3.13a4 4 0 0 1 0 7.75',
  layers: 'm12 2 10 5-10 5L2 7z M2 12l10 5 10-5 M2 17l10 5 10-5',
  logs: 'M6 3h9l4 4v14H5V3z M14 3v5h5 M8 12h8 M8 16h6',
  globe: 'M22 12a10 10 0 1 0-20 0 10 10 0 0 0 20 0 M2 12h20 M12 2a15 15 0 0 1 0 20 15 15 0 0 1 0-20',
  key: 'M14 4a6 6 0 0 1 6 6 6 6 0 0 1-8 5.65L8 20H4v-4l4.35-4A6 6 0 0 1 14 4Z M16 8h.01',
  settings: 'm12 2 2 3 3.6-.3.8 3.5L22 10v4l-3.6 1.8-.8 3.5L14 19l-2 3-2-3-3.6.3-.8-3.5L2 14v-4l3.6-1.8.8-3.5L10 5z M15 12a3 3 0 1 0-6 0 3 3 0 0 0 6 0',
  sun: 'M12 2v2m0 16v2M4.93 4.93l1.42 1.42m11.3 11.3 1.42 1.42M2 12h2m16 0h2M4.93 19.07l1.42-1.42m11.3-11.3 1.42-1.42 M17 12a5 5 0 1 0-10 0 5 5 0 0 0 10 0',
  moon: 'M21 13A9 9 0 1 1 11 3a7 7 0 0 0 10 10Z',
  logout: 'M10 17l5-5-5-5m5 5H3m9-8h7a2 2 0 0 1 2 2v12a2 2 0 0 1-2 2h-7',
  refresh: 'M20 6v5h-5 M4 18v-5h5 M20 11a8 8 0 0 0-14-5 M4 13a8 8 0 0 0 14 5',
  arrow: 'M4 12h15m-6-6 6 6-6 6',
  pulse: 'M2 12h5l3-7 4 14 3-7h5',
  gauge: 'M4 17a9 9 0 1 1 16 0 M12 13l4-4 M12 16h.01',
  coins: 'M21 6c0 2.2-4 4-9 4S3 8.2 3 6s4-4 9-4 9 1.8 9 4Z M3 6v6c0 2.2 4 4 9 4s9-1.8 9-4V6 M3 12v6c0 2.2 4 4 9 4s9-1.8 9-4v-6',
  chart: 'M3 3v18h18 M7 14l4-4 4 3 6-7',
  external: 'M13 5h6v6 M19 5l-8 8 M18 14v5H5V6h5',
  shield: 'M12 22S4 18 4 11V5l8-3 8 3v6c0 7-8 11-8 11 Z M9 11l2 2 4-4',
  menu: 'M4 6h16M4 12h16M4 18h16',
  close: 'm6 6 12 12M18 6 6 18',
  chevron: 'm9 6 6 6-6 6',
  plus: 'M12 5v14M5 12h14',
  inbox: 'M4 5h16l2 9v5H2v-5z M2 14h6l2 3h4l2-3h6',
  search: 'M15 10a5 5 0 1 1-10 0 5 5 0 0 1 10 0Z M14 14l5 5',
  upload: 'M12 16V4m-5 5 5-5 5 5 M4 16v4h16v-4',
  download: 'M12 4v12m-5-5 5 5 5-5 M4 17v3h16v-3',
  clock: 'M22 12a10 10 0 1 0-20 0 10 10 0 0 0 20 0 M12 6v6l4 2',
  bolt: 'm13 2-9 12h7l-1 8 10-12h-7z',
  check: 'm5 12 4 4L19 6',
  info: 'M22 12a10 10 0 1 0-20 0 10 10 0 0 0 20 0 M12 11v6 M12 7h.01',
  copy: 'M9 9h11v11H9z M15 5V4H4v11h1',
}
</script>

<template>
  <svg :width="size" :height="size" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path :d="paths[name]" /></svg>
</template>
