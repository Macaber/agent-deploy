import type {
  DirectoryFilter,
  OssCanaryResult,
  OssOrphanCleanupResponse,
  OssStatusResponse,
  OssWorkspaceDiagnosis,
  WorkspaceDetail,
  WorkspaceListResponse,
  WorkspaceStats,
} from '@/types';

/** Resolve an API path relative to the path the portal is served from. */
export function apiUrl(path: string): string {
  const pathname = window.location.pathname;
  const segments = pathname.split('/');
  let basePath = '/';
  if (segments.length > 1) {
    const last = segments[segments.length - 1];
    if (last.includes('.') || last === '') {
      basePath = `${segments.slice(0, segments.length - 1).join('/')}/`;
    } else {
      basePath = `${segments.join('/')}/`;
    }
  }
  if (!basePath.startsWith('/')) basePath = `/${basePath}`;
  if (!basePath.endsWith('/')) basePath += '/';
  return basePath + path;
}

async function cleanError(response: Response, prefix: string): Promise<string> {
  try {
    const text = await response.text();
    if (/<html/i.test(text)) {
      const doc = new DOMParser().parseFromString(text, 'text/html');
      const heading = doc.querySelector('h1')?.textContent?.trim();
      if (heading) return `${prefix}: ${heading}`;
      const title = doc.querySelector('title')?.textContent?.trim();
      if (title) return `${prefix}: ${title}`;
      const body = doc.body?.textContent?.trim();
      if (body) return `${prefix}: ${body.slice(0, 150).replace(/\s+/g, ' ')}`;
    }
    return `${prefix}: ${text.trim() || response.statusText}`;
  } catch {
    return `${prefix}: ${response.statusText}`;
  }
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const response = await fetch(apiUrl(path), {
    credentials: 'same-origin',
    ...init,
    headers: {
      ...(init?.body ? { 'Content-Type': 'application/json' } : {}),
      ...(init?.headers || {}),
    },
  });
  if (!response.ok) {
    // A stale/expired session should surface the login dialog instead of
    // leaving the operator with a generic 401 banner.
    if (
      response.status === 401 &&
      !path.includes('api/login') &&
      !path.includes('api/auth/check')
    ) {
      window.dispatchEvent(new CustomEvent('bw:unauthorized'));
    }
    throw new Error(await cleanError(response, init?.method === 'POST' ? '请求失败' : '读取失败'));
  }
  return (await response.json()) as T;
}

export interface AuthStatus {
  authenticated: boolean;
  authEnabled: boolean;
}

export const api = {
  auth: () => request<AuthStatus>('api/auth/check'),
  login: (username: string, password: string) =>
    request<unknown>('api/login', {
      method: 'POST',
      body: JSON.stringify({ username, password }),
    }),
  logout: () => request<unknown>('api/logout', { method: 'POST' }),
  list: (params: {
    namespace: string;
    page: number;
    pageSize: number;
    filter: DirectoryFilter;
    search: string;
  }) => {
    const query = new URLSearchParams({
      namespace: params.namespace,
      page: String(params.page),
      pageSize: String(params.pageSize),
    });
    if (params.filter && params.filter !== 'all') {
      query.set('filter', params.filter);
    }
    const q = params.search.trim();
    if (q) {
      query.set('search', q);
    }
    return request<WorkspaceListResponse>(`api/workspaces?${query.toString()}`);
  },
  stats: (namespace: string) =>
    request<WorkspaceStats>(`api/workspaces/stats?namespace=${encodeURIComponent(namespace)}`),
  status: (userId: string, namespace: string) =>
    request<WorkspaceDetail>(
      `api/workspaces?userId=${encodeURIComponent(userId)}&namespace=${encodeURIComponent(namespace)}&summary=true`,
    ),
  exportOa: async (params: {
    namespace: string;
    filter: DirectoryFilter;
    search: string;
  }): Promise<{ count: number; content: string }> => {
    const query = new URLSearchParams({ namespace: params.namespace });
    if (params.filter && params.filter !== 'all') {
      query.set('filter', params.filter);
    }
    const q = params.search.trim();
    if (q) {
      query.set('search', q);
    }
    const response = await fetch(apiUrl(`api/workspaces/export-oa?${query.toString()}`), {
      credentials: 'same-origin',
    });
    if (!response.ok) {
      if (response.status === 401) {
        window.dispatchEvent(new CustomEvent('bw:unauthorized'));
      }
      throw new Error(await cleanError(response, '导出失败'));
    }
    if (response.status === 204) {
      return { count: 0, content: '' };
    }
    const content = await response.text();
    const headerCount = Number(response.headers.get('X-Export-Count') || '0');
    const count = Number.isFinite(headerCount) && headerCount > 0 ? headerCount : Math.max(0, content.split(/\r?\n/).filter(Boolean).length - 1);
    return { count, content };
  },
  detail: (userId: string, namespace: string) =>
    request<WorkspaceDetail>(
      `api/workspaces?userId=${encodeURIComponent(userId)}&namespace=${encodeURIComponent(namespace)}`,
    ),
  create: (body: unknown) =>
    request<{ url?: string }>('api/workspaces', { method: 'POST', body: JSON.stringify(body) }),
  stop: (userId: string, namespace: string) =>
    request<unknown>('api/workspaces/stop', {
      method: 'POST',
      body: JSON.stringify({ userId, namespace }),
    }),
  wakeup: (userId: string, namespace: string) =>
    request<{ url?: string }>('api/workspaces/wakeup', {
      method: 'POST',
      body: JSON.stringify({ userId, namespace }),
    }),
  ossStatus: (refresh = false) =>
    request<OssStatusResponse>(`api/oss/status${refresh ? '?refresh=true' : ''}`),
  ossProbe: () =>
    request<OssCanaryResult>('api/oss/probe', {
      method: 'POST',
    }),
  ossDiagnose: (name: string, namespace: string) =>
    request<OssWorkspaceDiagnosis>(
      `api/oss/workspaces/diagnose?name=${encodeURIComponent(name)}&namespace=${encodeURIComponent(namespace)}`,
    ),
  ossCleanupOrphans: (podNames: string[]) =>
    request<OssOrphanCleanupResponse>('api/oss/orphans/cleanup', {
      method: 'POST',
      body: JSON.stringify({ podNames }),
    }),
};
