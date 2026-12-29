import { readFile } from 'node:fs/promises';
import path from 'node:path';

export const revalidate = false;

export async function GET() {
  const specPath = path.resolve(process.cwd(), '../api/openapi.yaml');
  const yaml = await readFile(specPath, 'utf8');
  return new Response(yaml, {
    headers: {
      'Content-Type': 'application/yaml; charset=utf-8',
    },
  });
}
