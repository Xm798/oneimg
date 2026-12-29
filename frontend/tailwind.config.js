/** @type {import('tailwindcss').Config} */
module.exports = {
  darkMode: 'class',
  content: [
    "./index.html",
    "./src/**/*.{vue,js,ts,jsx,tsx}",
  ],
  theme: {
    extend: {
      colors: {
        // The variables live in src/assets/tokens.css. Being plain CSS variables, they do not support opacity modifiers such as /50.
        oi: {
          bg: 'var(--oi-bg)',
          sheet: 'var(--oi-sheet)',
          raised: 'var(--oi-raised)',
          panel: 'var(--oi-panel)',
          hover: 'var(--oi-hover)',
          line: 'var(--oi-line)',
          'line-2': 'var(--oi-line-2)',
          ink: 'var(--oi-ink)',
          text: 'var(--oi-text)',
          muted: 'var(--oi-muted)',
          faint: 'var(--oi-faint)',
          accent: 'var(--oi-accent)',
          'accent-2': 'var(--oi-accent-2)',
          'accent-soft': 'var(--oi-accent-soft)',
          ring: 'var(--oi-ring)',
          sakura: 'var(--oi-sakura)',
          'sakura-soft': 'var(--oi-sakura-soft)',
          'chart-image': 'var(--oi-chart-image)',
          'chart-video': 'var(--oi-chart-video)',
          warn: 'var(--oi-warn)',
          'warn-soft': 'var(--oi-warn-soft)',
          danger: 'var(--oi-danger)',
          'danger-soft': 'var(--oi-danger-soft)',
          btn: 'var(--oi-btn)',
          'btn-ink': 'var(--oi-btn-ink)',
          scrim: 'var(--oi-scrim)',
        },
      },
      backgroundImage: {
        // The UiSelect arrow. A data URL cannot read CSS variables, so the light value of --oi-muted is used in both themes.
        'oi-caret': `url("data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 24 24' fill='%2380868c'%3E%3Cpath d='M12 15l-5-5h10z'/%3E%3C/svg%3E")`,
      },
      borderRadius: {
        oi: 'var(--oi-r)',
        'oi-lg': 'var(--oi-r-lg)',
      },
      fontFamily: {
        mono: ['SF Mono', 'Monaco', 'Menlo', 'Consolas', 'monospace'],
        oi: ['var(--oi-font)'],
        'oi-mono': ['var(--oi-mono)'],
      },
      boxShadow: {
        'oi-sm': 'var(--oi-shadow-sm)',
        oi: 'var(--oi-shadow)',
        'oi-lg': 'var(--oi-shadow-lg)',
      },
      animation: {
        'oi-fade': 'oi-fade 0.15s ease-out',
        'oi-dialog-in': 'oi-dialog-in 0.2s cubic-bezier(0.3, 0.7, 0.4, 1)',
        'oi-drawer-in': 'oi-drawer-in 0.25s cubic-bezier(0.3, 0.7, 0.4, 1)',
        'oi-toast-in': 'oi-toast-in 0.22s cubic-bezier(0.3, 0.7, 0.4, 1)',
        'oi-toast-out': 'oi-toast-out 0.18s ease-in forwards',
        'oi-pop-in': 'oi-pop-in 0.14s ease-out',
      },
      keyframes: {
        'oi-fade': { from: { opacity: '0' } },
        // The dialog is centered with left/top 50% plus translate, so both keyframes have to keep that offset.
        'oi-dialog-in': {
          from: { opacity: '0', transform: 'translate(-50%, calc(-50% + 10px)) scale(0.98)' },
          to: { opacity: '1', transform: 'translate(-50%, -50%)' },
        },
        'oi-drawer-in': { from: { opacity: '0', transform: 'translateX(24px)' } },
        'oi-toast-in': { from: { opacity: '0', transform: 'translateY(-10px) scale(0.97)' } },
        'oi-toast-out': { to: { opacity: '0', transform: 'translateY(-10px) scale(0.97)' } },
        'oi-pop-in': { from: { opacity: '0', transform: 'translateY(4px) scale(0.98)' } },
      },
    },
  },
  plugins: [],
}

