import { useEffect, useState } from 'react';
import { useParams } from 'react-router-dom';
import { Card, Badge, statusVariant } from '@/components/UI';
import { ScoreBreakdown } from '@/components/Charts/ScoreBreakdown';
import { CorrectnessGauge } from '@/components/Charts/CorrectnessGauge';
import { getTest } from '@/lib/api';
import { getApiKey } from '@/lib/auth';
import { useLeaderboardStore } from '@/store/leaderboard';
import type { LeaderboardEntry, TestResult } from '@/types/leaderboard';

const SINGLE_CONTESTANT_TPS_REF = 10000;
const SINGLE_CONTESTANT_P99_REF_US = 5000;

function clamp(value: number, lo: number, hi: number): number {
  return Math.min(hi, Math.max(lo, value));
}

export function computeNormalizedBreakdown(
  tps: number,
  p99: number,
  correctness: number,
  entries: LeaderboardEntry[],
): { tpsScore: number; latencyScore: number; correctnessScore: number } {
  const pool = entries.filter((e) => !e.disqualified && e.status !== 'disqualified');

  let tpsScore = 0;
  let latencyScore = 0;

  if (pool.length >= 2) {
    const tpsValues = pool.map((e) => e.tps);
    const p99Values = pool.map((e) => e.p99_us);
    const minTps = Math.min(...tpsValues);
    const maxTps = Math.max(...tpsValues);
    const minP99 = Math.min(...p99Values);
    const maxP99 = Math.max(...p99Values);

    tpsScore = maxTps > minTps
      ? ((tps - minTps) / (maxTps - minTps)) * 100
      : (tps > 0 ? 100 : 0);
    latencyScore = maxP99 > minP99
      ? (1 - (p99 - minP99) / (maxP99 - minP99)) * 100
      : (p99 > 0 ? 100 : 0);
  } else {
    tpsScore = tps > 0 ? (tps / SINGLE_CONTESTANT_TPS_REF) * 100 : 0;
    latencyScore = p99 > 0 ? (1 - p99 / SINGLE_CONTESTANT_P99_REF_US) * 100 : 0;
  }

  return {
    tpsScore: clamp(tpsScore, 0, 100),
    latencyScore: clamp(latencyScore, 0, 100),
    correctnessScore: clamp(correctness * 100, 0, 100),
  };
}

export function ResultsPage() {
  const { testId } = useParams();
  const apiKey = getApiKey() || '';
  const [result, setResult] = useState<TestResult | null>(null);
  const entries = useLeaderboardStore((s) => s.entries);
  const fetchLeaderboard = useLeaderboardStore((s) => s.fetchLeaderboard);

  useEffect(() => {
    if (!testId) return;
    let stop = false;
    const poll = async () => {
      try {
        const [r] = await Promise.all([getTest(testId, apiKey), fetchLeaderboard()]);
        if (!stop) setResult(r);
      } catch {
        /* ignore */
      }
    };
    poll();
    const id = window.setInterval(poll, 2000);
    return () => {
      stop = true;
      window.clearInterval(id);
    };
  }, [testId, apiKey, fetchLeaderboard]);

  const entry = entries.find((e) => e.contestant_id === result?.test.contestant_id);
  const m = result?.live_metrics ?? {};
  const p50 = Number(m['p50_latency_us'] ?? entry?.p50_us ?? 0);
  const p90 = Number(m['p90_latency_us'] ?? entry?.p90_us ?? 0);
  const p99 = Number(m['p99_latency_us'] ?? entry?.p99_us ?? 0);
  const tps = Number(m['tps'] ?? entry?.tps ?? 0);
  const correctness = Number(m['correctness_rate'] ?? entry?.correctness_rate ?? 0);
  const score = result?.test.final_score ?? entry?.score ?? 0;
  const { tpsScore, latencyScore, correctnessScore } = computeNormalizedBreakdown(
    tps,
    p99,
    correctness,
    entries,
  );

  return (
    <div className="p-8 max-w-3xl">
      <h1 className="text-2xl font-bold mb-4 font-mono text-accent-green">Test Results</h1>
      <div className="grid md:grid-cols-2 gap-4">
        <Card>
          <div className="flex items-center gap-2 mb-3">
            <span className="font-mono text-gray-400">Status:</span>
            <Badge variant={statusVariant(result?.test.status || 'idle')}>
              {result?.test.status || 'loading…'}
            </Badge>
          </div>
          <ScoreBreakdown
            tps={tpsScore}
            latency={latencyScore}
            correctness={correctnessScore}
            score={score}
          />
        </Card>
        <Card>
          <div className="flex items-center gap-6">
            <CorrectnessGauge value={correctness} />
            <div className="font-mono text-sm space-y-2 flex-1">
              <Metric label="P50 latency" value={`${p50} µs`} />
              <Metric label="P90 latency" value={`${p90} µs`} />
              <Metric label="P99 latency" value={`${p99} µs`} />
              <Metric label="TPS" value={tps.toFixed(0)} />
              <Metric label="Correctness" value={`${(correctness * 100).toFixed(2)}%`} />
            </div>
          </div>
        </Card>
      </div>
    </div>
  );
}

function Metric({ label, value }: { label: string; value: string }) {
  return (
    <div className="flex justify-between">
      <span className="text-gray-400">{label}</span>
      <span className="text-gray-200">{value}</span>
    </div>
  );
}
