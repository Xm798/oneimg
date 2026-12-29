import { basePath, llmSource } from '@/lib/llms';

export const revalidate = false;

export async function GET() {
  const index = await llmSource.index();
  const text = [
    index,
    '',
    '## Machine-Readable Artifacts',
    `- [Full Documentation (llms-full.txt)](${basePath}/llms-full.txt): Complete documentation concatenated into a single Markdown file`,
    `- [OpenAPI 3.1 Specification](${basePath}/openapi.yaml): Raw OneImg API v1 OpenAPI YAML schema`,
  ].join('\n');

  return new Response(text, {
    headers: {
      'Content-Type': 'text/plain; charset=utf-8',
    },
  });
}
