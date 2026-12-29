'use client';

import { RootProvider } from 'fumadocs-ui/provider/next';
import type { ReactNode } from 'react';
import StaticSearchDialog from '@/components/search';

const zhTranslations: Record<string, string> = {
  displayName: '简体中文',
  'Search(search dialog)': '搜索文档…',
  'Search(search trigger)': '搜索',
  'Open Search(search trigger)(aria-label)': '打开搜索',
  'Close Search(search dialog)(aria-label)': '关闭搜索',
  'No results found(search dialog)': '未找到匹配结果',
  'Search failed(search dialog)': '搜索失败',
  'On this page(table of contents)': '本页目录',
  'No Headings(table of contents)': '无目录',
  'Table of Contents(inline table of contents)': '目录',
  'Previous Page(pagination)': '上一页',
  'Next Page(pagination)': '下一页',
  'Last updated on(page footer)': '最后更新于',
  'Edit on GitHub(edit page)': '在 GitHub 上编辑此页',
  'Theme(site menu)': '主题',
  'Light(theme switcher)(aria-label)': '浅色',
  'Dark(theme switcher)(aria-label)': '深色',
  'System(theme switcher)(aria-label)': '跟随系统',
  'Toggle Theme(theme switcher)(aria-label)': '切换主题',
  'Hide Sidebar(sidebar)': '收起侧栏',
  'Show Sidebar(sidebar)': '展开侧栏',
  'Close Sidebar(sidebar)(aria-label)': '关闭侧栏',
  'Open Sidebar(sidebar)(aria-label)': '打开侧栏',
  'Collapse Sidebar(sidebar)(aria-label)': '折叠侧栏',
  'Copy Text(code block)(aria-label)': '复制代码',
  'Copied Text(code block)(aria-label)': '已复制',
  'Copy Anchor Link(heading anchor)(aria-label)': '复制标题链接',
  'Copied Anchor Link(heading anchor)(aria-label)': '已复制链接',
  'Copy Markdown(page actions)': '复制 Markdown',
  'Copied Markdown(page actions)': '已复制 Markdown',
  'Open(page actions)': '打开',
  'View as Markdown(page actions)': '查看 Markdown',
  'Open in GitHub(page actions)': '在 GitHub 中查看',
  'Open in ChatGPT(page actions)': '在 ChatGPT 中打开',
  'Open in Claude(page actions)': '在 Claude 中打开',
  'Open in Cursor(page actions)': '在 Cursor 中打开',
  'Page Not Found(404 not found page)': '页面不存在',
  'Back to Home(404 not found page)': '返回首页',
  'Skip to Content(skip link)': '跳至正文',
};

export function Provider({ children }: { children: ReactNode }) {
  return (
    <RootProvider
      search={{
        SearchDialog: StaticSearchDialog,
      }}
      i18n={{
        locale: 'zh-CN',
        translations: zhTranslations,
      }}
    >
      {children}
    </RootProvider>
  );
}
