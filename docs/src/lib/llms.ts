import type { InferPageType } from 'fumadocs-core/source';
import { llms } from 'fumadocs-core/source/llms';
import { source } from '@/lib/source';

export const basePath = process.env.NEXT_PUBLIC_BASE_PATH ?? '';

export type DocPage = InferPageType<typeof source>;

export function getMarkdownPath(page: DocPage): string {
  const slug = page.slugs.length > 0 ? page.slugs.join('/') : 'index';
  return `${basePath}/llms.mdx/${slug}.md`;
}

export async function renderPageMarkdown(page: DocPage): Promise<string> {
  const raw = await page.data.getText('raw');
  const body = raw.replace(/^---\r?\n[\s\S]*?\r?\n---\r?\n*/, '').trim();
  const header = [`# ${page.data.title}`, `URL: ${basePath}${page.url}`];
  if (page.data.description) {
    header.push('', `> ${page.data.description}`);
  }
  return `${header.join('\n')}\n\n${body}`;
}

export const llmSource = llms(source, {
  renderPage: renderPageMarkdown,
  renderUrl(item) {
    if (item.url.endsWith('.md')) {
      return `${basePath}/llms.mdx${item.url}`;
    }
    const clean = item.url.replace(/\/$/, '');
    const mdPath = clean === '' ? '/index.md' : `${clean}.md`;
    return `${basePath}/llms.mdx${mdPath}`;
  },
});
