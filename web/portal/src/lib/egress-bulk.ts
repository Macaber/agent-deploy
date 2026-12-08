export type BulkRow = Record<string, string | number | Record<string, string>>;
export const bulkFields = {
 ips: ['cidr', 'protocol', 'port'],
 domains: ['host', 'port'],
 services: ['name', 'namespace', 'podSelector', 'protocol', 'port'],
 httpURLs: ['host', 'port', 'matchType', 'path', 'methods'],
} as const;
export const httpMethods = ['GET', 'POST', 'PUT', 'DELETE', 'PATCH', 'HEAD', 'OPTIONS'];
export type BulkGroup = keyof typeof bulkFields;
export function parseBulk(group: BulkGroup, text: string): BulkRow[] {
 const result: BulkRow[] = [];
 for (const [index, raw] of text.split(/\r?\n/).entries()) {
  if (!raw.trim()) continue;
  const cells = raw.includes('\t') ? raw.trim().split('\t').map(s => s.trim()) : raw.trim().split(/\s+/);
  const fields = bulkFields[group];
  if (cells.length !== fields.length || cells.some(s => !s)) throw new Error(`第 ${index + 1} 行：需要 ${fields.length} 列，请使用 Tab 或空格分隔`);
  const row: BulkRow = Object.fromEntries(fields.map((field, i) => [field, cells[i]]));
  const port = String(row.port);
  if (!/^\d+$/.test(port) || Number(port) < 1 || Number(port) > 65535) throw new Error(`第 ${index + 1} 行：端口须为 1–65535 的整数`);
  row.port = Number(port);
  if ('protocol' in row) {
   row.protocol = String(row.protocol).toUpperCase();
   if (!['TCP', 'UDP'].includes(row.protocol)) throw new Error(`第 ${index + 1} 行：协议须为 TCP 或 UDP`);
  }
  if (group === 'domains' || group === 'httpURLs') row.host = String(row.host).toLowerCase();
  if (group === 'httpURLs') {
   row.matchType = String(row.matchType).toLowerCase();
   if (!['exact', 'prefix'].includes(String(row.matchType))) throw new Error(`第 ${index + 1} 行：匹配方式须为 exact 或 prefix`);
   if (!String(row.path).startsWith('/')) throw new Error(`第 ${index + 1} 行：路径须以 / 开头`);
   const raw = String(row.methods).trim();
   if (raw === '*' || raw.toUpperCase() === 'ALL') {
    row.methods = '';
   } else {
    const methods = raw.split(',').map(s => s.trim().toUpperCase()).filter(Boolean);
    if (!methods.length || methods.some(m => !httpMethods.includes(m)))
     throw new Error(`第 ${index + 1} 行：HTTP 方法须为 GET/POST/PUT/DELETE/PATCH/HEAD/OPTIONS（逗号分隔），不限方法请填 *`);
    row.methods = methods.join(',');
   }
  }
  if (group === 'services') {
   const keys = new Set<string>();
   for (const pair of String(row.podSelector).split(',')) {
    const at = pair.indexOf('=');
    const key = pair.slice(0, at);
    if (at < 1 || at === pair.length - 1 || keys.has(key)) throw new Error(`第 ${index + 1} 行：Pod 标签须为不重复的 key=value，逗号分隔`);
    keys.add(key);
   }
  }
  result.push(row);
 }
 if (!result.length) throw new Error('请先粘贴规则');
 return result;
}
export function formatBulk(group: BulkGroup, rows: BulkRow[]): string {
 return rows.map(row => bulkFields[group].map(field => group === 'httpURLs' && field === 'methods' && !String(row[field] ?? '') ? '*' : String(row[field] ?? '')).join('\t')).join('\n');
}
