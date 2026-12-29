/**
 * Lightweight global single-playback coordinator for inline voice messages and round video notes.
 * Starting playback on one player automatically pauses whichever player was previously active.
 */

type PauseCallback = () => void;

let activeOwner: symbol | null = null;
let activePause: PauseCallback | null = null;

export function claimExclusivePlayback(owner: symbol, pause: PauseCallback): void {
  if (activeOwner && activeOwner !== owner) {
    const prevPause = activePause;
    activeOwner = null;
    activePause = null;
    prevPause?.();
  }
  activeOwner = owner;
  activePause = pause;
}

export function releaseExclusivePlayback(owner: symbol): void {
  if (activeOwner === owner) {
    activeOwner = null;
    activePause = null;
  }
}
