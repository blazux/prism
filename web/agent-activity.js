// Visual activity only. The server's task status remains the source of truth;
// waiting for the first fragment is preparation, not measured prefill progress.
(function () {
  'use strict';
  const phases = new Set(['idle', 'preparing', 'thinking', 'responding', 'tools', 'waiting', 'done', 'error']);
  const activeStatuses = new Set(['queued', 'running', 'waiting_for_input', 'waiting_for_approval']);
  const sources = { chat: fresh(), room: fresh() };
  let selected = 'chat', replaying = false;

  function fresh() { return { phase: 'idle', running: false, waiting: false, thinking: false, tail: '', tools: new Set(), timer: null }; }
  function publish(source) {
    if (source === selected && !replaying) window.dispatchEvent(new CustomEvent('prism-agent-activity', { detail: current() }));
  }
  function current() { return { phase: sources[selected].phase }; }
  function phase(source, value) {
    const state = sources[source];
    if (!phases.has(value) || state.phase === value) return;
    state.phase = value; publish(source);
  }
  function cancelTimer(state) { if (state.timer !== null) clearTimeout(state.timer); state.timer = null; }
  function reset(source = 'chat') {
    if (!sources[source]) return;
    const changed = sources[source].phase !== 'idle';
    cancelTimer(sources[source]); sources[source] = fresh();
    if (changed) publish(source);
  }
  function select(source) {
    if (!sources[source] || source === selected) return;
    selected = source; publish(source);
  }
  function finish(source, value) {
    const state = sources[source];
    cancelTimer(state);
    state.running = false; state.waiting = false; state.thinking = false; state.tail = ''; state.tools.clear();
    phase(source, value);
    if (replaying || value === 'idle') return;
    state.timer = setTimeout(() => { state.timer = null; phase(source, 'idle'); }, value === 'error' ? 2000 : 1100);
  }
  function resume(source = 'chat') {
    const state = sources[source];
    if (!state?.running) return;
    state.waiting = false;
    phase(source, state.tools.size ? 'tools' : 'preparing');
  }
  function handle(message, source = 'chat') {
    const state = sources[source];
    if (!state || !message) return;
    const type = message.type;
    if (type === 'chat_reset' || type === 'disconnected') { reset(source); return; }
    if (type === 'run_status') {
      const status = message.status;
      if (activeStatuses.has(status)) {
        const wasRunning = state.running, wasWaiting = state.waiting;
        cancelTimer(state); state.running = true;
        state.waiting = status === 'waiting_for_input' || status === 'waiting_for_approval';
        if (state.waiting) phase(source, 'waiting');
        else if (!wasRunning || wasWaiting) phase(source, state.tools.size ? 'tools' : 'preparing');
      } else if (['complete', 'completed'].includes(status)) {
        if (state.running && !replaying) finish(source, 'done');
        else if (state.phase !== 'done') reset(source);
      } else if (['failed', 'error', 'timed_out', 'interrupted'].includes(status)) {
        if (state.running && !replaying) finish(source, 'error');
        else if (state.phase !== 'error') reset(source);
      } else if (state.running || !['done', 'error'].includes(state.phase)) reset(source);
      return;
    }
    if (type === 'chat_receipt') {
      if (message.status === 'accepted' && !message.replayed && !state.running) handle({ type: 'run_status', status: 'queued' }, source);
      if (!state.running && ['invalid', 'conflict', 'rejected'].includes(message.status)) finish(source, 'error');
      return;
    }
    // A request-level error (for example changing model while busy) does not
    // terminate the current task. Its final run_status decides success/failure.
    if (type === 'error') return;
    if (!state.running) return;
    if (type === 'approval_request' || type === 'secret_request') {
      state.waiting = true; phase(source, 'waiting'); return;
    }
    if (type === 'activity_phase') {
      if (!['preparing', 'thinking', 'responding'].includes(message.phase)) return;
      if (message.phase === 'thinking') state.thinking = true;
      if (message.phase === 'preparing' || message.phase === 'responding') state.thinking = false;
      if (!state.waiting && phases.has(message.phase)) phase(source, state.tools.size ? 'tools' : message.phase);
      return;
    }
    if (type === 'tool_use') {
      state.tools.add(message.id || 'tool'); state.thinking = false; state.tail = '';
      if (!state.waiting) phase(source, 'tools');
    } else if (type === 'tool_result') {
      state.tools.delete(message.id || 'tool');
      if (!state.waiting) phase(source, state.tools.size ? 'tools' : 'preparing');
    } else if (type === 'stream') {
      const content = String(message.content || ''), joined = state.tail + content;
      let lastTag;
      for (const tag of joined.matchAll(/<\/?think>/g)) { state.thinking = tag[0] === '<think>'; lastTag = tag; }
      state.tail = joined.slice(-7);
      if (!state.waiting && !state.tools.size && message.content) {
        const closed = lastTag?.[0] === '</think>' && lastTag.index + lastTag[0].length === joined.length;
        phase(source, state.thinking ? 'thinking' : closed ? 'preparing' : 'responding');
      }
    } else if (type === 'stream_end') {
      state.thinking = false; state.tail = '';
      // This ends a segment, not the task. Tools or another model call may follow.
    }
  }
  function replay(status, events = [], source = 'chat') {
    if (!sources[source]) return;
    replaying = true;
    try {
      reset(source);
      if (activeStatuses.has(status)) {
        handle({ type: 'run_status', status: 'running' }, source);
        for (const event of events) handle(event, source);
        handle({ type: 'run_status', status }, source);
      }
    } finally { replaying = false; }
    publish(source);
  }
  window.PrismAgentActivity = { current, handle, reset, resume, replay, select };
})();
