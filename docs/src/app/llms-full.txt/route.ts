import { llmSource } from '@/lib/llms';

export const revalidate = false;

export async function GET() {
  const text = await llmSource.full();
  return new Response(text, {
    headers: {
      'Content-Type': 'text/plain; charset=utf-8',
    },
  });
}
