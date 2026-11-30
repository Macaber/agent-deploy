import { memo, useMemo, useSyncExternalStore } from 'react';
import { Clock } from 'lucide-react';
import { formatDateTime, formatDuration } from '@/lib/utils';

let currentNow = Date.now();
let timerId: number | null = null;
const listeners = new Set<() => void>();

function notifyListeners() {
  if (typeof document !== 'undefined' && document.hidden) return;
  currentNow = Date.now();
  listeners.forEach((listener) => listener());
}

function handleVisibilityChange() {
  if (typeof document !== 'undefined' && !document.hidden) {
    currentNow = Date.now();
    listeners.forEach((listener) => listener());
  }
}

function subscribeNow(listener: () => void): () => void {
  listeners.add(listener);
  if (listeners.size === 1 && typeof window !== 'undefined') {
    currentNow = Date.now();
    timerId = window.setInterval(notifyListeners, 1000);
    document.addEventListener('visibilitychange', handleVisibilityChange);
  }
  return () => {
    listeners.delete(listener);
    if (listeners.size === 0 && typeof window !== 'undefined') {
      if (timerId !== null) {
        window.clearInterval(timerId);
        timerId = null;
      }
      document.removeEventListener('visibilitychange', handleVisibilityChange);
    }
  };
}

function getNowSnapshot(): number {
  return currentNow;
}

const RunningElapsedText = memo(function RunningElapsedText({ startMs }: { startMs: number }) {
  const now = useSyncExternalStore(subscribeNow, getNowSnapshot, getNowSnapshot);
  return <>{formatDuration(Math.max(0, now - startMs))}</>;
});

export const RunningDuration = memo(function RunningDuration({
  startedAt,
  variant = 'table',
}: {
  startedAt?: string;
  variant?: 'table' | 'card';
}) {
  const startMs = useMemo(() => {
    if (!startedAt) return Number.NaN;
    return new Date(startedAt).getTime();
  }, [startedAt]);

  if (!startedAt) {
    if (variant === 'card') {
      return <span className="text-muted-foreground">运行中</span>;
    }
    return (
      <div className="flex items-center gap-1.5 text-[12px] text-muted-foreground">
        <Clock className="size-3.5 shrink-0" strokeWidth={1.5} />
        <span>运行中</span>
      </div>
    );
  }

  const validStart = !Number.isNaN(startMs);
  const formattedStart = formatDateTime(startedAt);

  if (variant === 'card') {
    return (
      <span className="font-mono text-emerald-600 dark:text-emerald-400">
        已运行 {validStart ? <RunningElapsedText startMs={startMs} /> : '—'}
        <span className="ml-1.5 font-sans text-muted-foreground">(起: {formattedStart})</span>
      </span>
    );
  }

  return (
    <div className="min-w-0">
      <div className="flex items-center gap-1.5 text-[12px] font-medium text-emerald-600 dark:text-emerald-400">
        <Clock className="size-3.5 shrink-0" strokeWidth={1.5} />
        <span className="font-mono">
          已运行 {validStart ? <RunningElapsedText startMs={startMs} /> : '—'}
        </span>
      </div>
      <div
        className="mt-0.5 font-mono text-[11px] text-muted-foreground"
        title={`运行起始时间: ${formattedStart}`}
      >
        起: {formattedStart}
      </div>
    </div>
  );
});
