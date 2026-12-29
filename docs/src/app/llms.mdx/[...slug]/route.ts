import { notFound } from 'next/navigation';
import { renderPageMarkdown } from '@/lib/llms';
import { source } from '@/lib/source';

export const revalidate = false;

export async function GET(
  _req: Request,
  context: { params: Promise<{ slug: string[] }> },
) {
  const { slug } = await context.params;
  if (!slug.length) notFound();

  const last = slug[slug.length - 1];
  if (!last.endsWith('.md')) notFound();

  const normalized = [...slug.slice(0, -1), last.slice(0, -3)];
  const pageSlugs =
    normalized.length === 1 && normalized[0] === 'index' ? [] : normalized;

  const page = source.getPage(pageSlugs);
  if (!page) notFound();

  const markdown = await renderPageMarkdown(page);
  return new Response(markdown, {
    headers: {
      'Content-Type': 'text/markdown; charset=utf-8',
    },
  });
}

export function generateStaticParams() {
  return source.getPages().map((page) => {
    const slug = page.slugs.length > 0 ? [...page.slugs] : ['index'];
    slug[slug.length - 1] = `${slug[slug.length - 1]}.md`;
    return { slug };
  });
}
