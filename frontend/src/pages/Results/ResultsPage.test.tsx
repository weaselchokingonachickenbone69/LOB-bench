import { describe, it, expect, vi, beforeEach } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { computeNormalizedBreakdown, ResultsPage } from './ResultsPage';
import { useLeaderboardStore } from '@/store/leaderboard';
import * as api from '@/lib/api';

describe('computeNormalizedBreakdown', () => {
  it('returns zeros when no live activity has occurred', () => {
    expect(computeNormalizedBreakdown(0, 0, 0, [])).toEqual({
      tpsScore: 0,
      latencyScore: 0,
      correctnessScore: 0,
    });
  });

  it('normalizes TPS and P99 latency continuously for a single contestant', () => {
    const out = computeNormalizedBreakdown(2500, 1000, 0.99, []);
    expect(out.tpsScore).toBeCloseTo(25, 5);
    expect(out.latencyScore).toBeCloseTo(80, 5);
    expect(out.correctnessScore).toBeCloseTo(99, 5);
  });

  it('computes min-max field normalization matching control-plane scorer across contestants', () => {
    const entries = [
      {
        rank: 1,
        contestant_id: 'fast',
        contestant_name: 'Fast',
        score: 90,
        p50_us: 100,
        p90_us: 200,
        p99_us: 300,
        tps: 8000,
        correctness_rate: 1.0,
        status: 'completed' as const,
      },
      {
        rank: 2,
        contestant_id: 'mid',
        contestant_name: 'Mid',
        score: 60,
        p50_us: 300,
        p90_us: 500,
        p99_us: 800,
        tps: 5000,
        correctness_rate: 0.95,
        status: 'completed' as const,
      },
      {
        rank: 3,
        contestant_id: 'slow',
        contestant_name: 'Slow',
        score: 20,
        p50_us: 800,
        p90_us: 1000,
        p99_us: 1300,
        tps: 2000,
        correctness_rate: 1.0,
        status: 'completed' as const,
      },
    ];

    const mid = computeNormalizedBreakdown(5000, 800, 0.95, entries);
    expect(mid.tpsScore).toBeCloseTo(50, 5);
    expect(mid.latencyScore).toBeCloseTo(50, 5);
    expect(mid.correctnessScore).toBeCloseTo(95, 5);
  });
});

describe('ResultsPage', () => {
  beforeEach(() => {
    useLeaderboardStore.setState({
      entries: [
        {
          rank: 1,
          contestant_id: 'alice',
          contestant_name: 'Alice',
          score: 88.4,
          p50_us: 120,
          p90_us: 250,
          p99_us: 400,
          tps: 9000,
          correctness_rate: 1,
          status: 'completed',
        },
        {
          rank: 2,
          contestant_id: 'bob',
          contestant_name: 'Bob',
          score: 50,
          p50_us: 400,
          p90_us: 800,
          p99_us: 1400,
          tps: 3000,
          correctness_rate: 1,
          status: 'completed',
        },
      ],
    });
    vi.spyOn(useLeaderboardStore.getState(), 'fetchLeaderboard').mockResolvedValue();
    vi.spyOn(api, 'getTest').mockResolvedValue({
      test: { id: 'test-1', contestant_id: 'bob', status: 'completed', final_score: 44.0 },
      live_metrics: {
        p50_latency_us: '400',
        p90_latency_us: '800',
        p99_latency_us: '1400',
        tps: '3000',
        correctness_rate: '1',
      },
    });
  });

  it('renders live test metrics and normalized score breakdown', async () => {
    render(
      <MemoryRouter initialEntries={['/results/test-1']}>
        <Routes>
          <Route path="/results/:testId" element={<ResultsPage />} />
        </Routes>
      </MemoryRouter>,
    );

    await waitFor(() => {
      expect(screen.getByText('Composite Score: 44.0')).toBeInTheDocument();
    });
    expect(screen.getByText('1400 µs')).toBeInTheDocument();
    expect(screen.getByText('3000')).toBeInTheDocument();
    expect(screen.getByText('100.00%')).toBeInTheDocument();
  });
});
