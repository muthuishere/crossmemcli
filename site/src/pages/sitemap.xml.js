const pages = import.meta.glob('./*.astro');
const skip = new Set(['404']);
export function GET({ site }) {
  const origin = (site ? site.origin : 'https://muthuishere.github.io') + import.meta.env.BASE_URL.replace(/\/$/, '');
  const urls = Object.keys(pages)
    .map((p) => p.replace('./', '').replace('.astro', ''))
    .filter((n) => !skip.has(n))
    .map((n) => (n === 'index' ? origin + '/' : origin + '/' + n))
    .sort();
  const body = '<?xml version="1.0" encoding="UTF-8"?>\n<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">\n' +
    urls.map((u) => '  <url><loc>' + u + '</loc></url>').join('\n') + '\n</urlset>\n';
  return new Response(body, { headers: { 'Content-Type': 'application/xml' } });
}
