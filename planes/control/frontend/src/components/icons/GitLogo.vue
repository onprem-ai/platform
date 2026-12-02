<template>
  <!-- The Git logomark by Jason Long (https://git-scm.com/community/logos), licensed
       CC BY 3.0 (https://creativecommons.org/licenses/by/3.0/). The path is the
       published SVG's, unchanged; its one color is the text color (currentColor), as
       the one-color versions (Git-Icon-Black.svg, Git-Icon-White.svg) for light and
       dark backgrounds, so it follows the theme. -->
  <svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 78 78" role="img" :aria-label="label">
    <title>{{ label }}</title>
    <path
      fill="currentColor"
      transform="translate(10 10) rotate(-45 29 29)"
      d="M5,58c-2.76142,0 -5,-2.23858 -5,-5v-48c0,-2.76142 2.23858,-5 5,-5h33v12.54404c-2.06553,0.94801 -3.5,3.03446 -3.5,5.45596c0,0.73514 0.13221,1.43941 0.37415,2.09031l-15.28384,15.28384c-0.6509,-0.24194 -1.35517,-0.37415 -2.09031,-0.37415c-3.31371,0 -6,2.68629 -6,6c0,3.31371 2.68629,6 6,6c3.31371,0 6,-2.68629 6,-6c0,-0.73514 -0.13221,-1.43941 -0.37415,-2.09031l14.87415,-14.87415l0,11.50851c-2.06553,0.94801 -3.5,3.03446 -3.5,5.45596c0,3.31371 2.68629,6 6,6c3.31371,0 6,-2.68629 6,-6c0,-2.42149 -1.43447,-4.50795 -3.5,-5.45596l0,-12.08808c2.06553,-0.94801 3.5,-3.03446 3.5,-5.45596c0,-2.42149 -1.43447,-4.50795 -3.5,-5.45596l0,-12.54404h10c2.76142,0 5,2.23858 5,5v48c0,2.76142 -2.23858,5 -5,5z"
    />
  </svg>
</template>

<script setup lang="ts">
defineProps<{ label: string }>()
</script>
