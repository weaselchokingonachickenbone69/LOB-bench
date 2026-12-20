import { create } from 'zustand';
import type { ConnectionStatus, LeaderboardEntry } from '@/types/leaderboard';
import { getLeaderboard } from '@/lib/api';
import { wsManager } from '@/lib/websocket';

const REST_POLL_INTERVAL_MS = 3000;

interface LeaderboardState {
  entries: LeaderboardEntry[];
  lastUpdated: number;
  connectionStatus: ConnectionStatus;
  _pollTimer: ReturnType<typeof setInterval> | null;
  setEntries: (entries: LeaderboardEntry[]) => void;
  setConnectionStatus: (s: ConnectionStatus) => void;
  fetchLeaderboard: () => Promise<void>;
  connectWebSocket: () => void;
}

export const useLeaderboardStore = create<LeaderboardState>((set, get) => ({
  entries: [],
  lastUpdated: 0,
  connectionStatus: 'disconnected',
  _pollTimer: null,

  setEntries: (incoming) => {
    const prev = get().entries;
    const prevRank = new Map(prev.map((e) => [e.contestant_id, e.rank]));
    const entries = incoming.map((e) => {
      const before = prevRank.get(e.contestant_id);
      return {
        ...e,
        previousRank: before,
        rankChange: before !== undefined ? before - e.rank : 0,
      };
    });
    set({ entries, lastUpdated: Date.now() });
  },

  setConnectionStatus: (connectionStatus) => {
    set({ connectionStatus });
    const state = get();
    if (connectionStatus === 'connected') {
      if (state._pollTimer) {
        clearInterval(state._pollTimer);
        set({ _pollTimer: null });
      }
    } else if (connectionStatus === 'disconnected' && !state._pollTimer) {
      const timer = setInterval(() => get().fetchLeaderboard(), REST_POLL_INTERVAL_MS);
      set({ _pollTimer: timer });
    }
  },

  fetchLeaderboard: async () => {
    try {
      const res = await getLeaderboard();
      get().setEntries(res.entries || []);
    } catch {
      /* keep stale data */
    }
  },

  connectWebSocket: () => {
    wsManager.onStatus((s) => get().setConnectionStatus(s));
    wsManager.onMessage((data) => {
      const msg = data as { entries?: LeaderboardEntry[] };
      if (msg?.entries) {
        get().setEntries(msg.entries);
      }
    });
    wsManager.connect();
  },
}));
