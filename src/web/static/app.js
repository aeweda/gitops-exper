"use strict";

const $ = (id) => document.getElementById(id);

// fetchJSON never throws: a network error or a non-JSON body becomes ok=false.
async function fetchJSON(path, options) {
  try {
    const res = await fetch(path, options);
    const body = await res.json().catch(() => ({}));
    return { ok: res.ok, body };
  } catch {
    return { ok: false, body: {} };
  }
}

async function showEnvironment() {
  const { body } = await fetchJSON("/env.json");
  const env = body.env || "unknown";
  $("env").textContent = env;
  $("web-version").textContent = body.version || "unknown";
  document.body.dataset.env = env;
  document.title = `gitops-lab (${env})`;
}

async function showApi() {
  const version = await fetchJSON("/api/version");
  $("api-version").textContent = version.body.version ?? "unreachable";
  $("api-env").textContent = version.body.env ?? "unreachable";

  const ready = await fetchJSON("/api/readyz");
  $("api-ready").textContent = ready.ok ? "yes" : ready.body.error ?? "no (api unreachable)";
  $("api-ready-dot").dataset.state = ready.ok ? "ok" : "bad";
}

// ---- Jobs ----

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

function jobDetail(job) {
  if (job.status === "done") return `sha256 ${job.result.slice(0, 16)}…`;
  if (job.status === "retrying") return `attempt ${job.attempts}: ${job.last_error}`;
  if (job.status === "failed") return job.error;
  return "";
}

function newJobItem() {
  const item = document.createElement("li");
  const id = document.createElement("span");
  id.className = "id";
  const pill = document.createElement("span");
  pill.className = "pill";
  const detail = document.createElement("span");
  detail.className = "detail";
  item.append(id, pill, detail);
  return { item, id, pill, detail };
}

function showJob(row, id, status, detail) {
  row.id.textContent = id;
  row.pill.textContent = status;
  row.pill.dataset.status = status;
  row.detail.textContent = detail ?? "";
}

// trackJob polls until the job is done or has failed for good. Retries can
// take a while, so it gives up only after five minutes.
async function trackJob(id, row) {
  for (let i = 0; i < 300; i++) {
    const { ok, body } = await fetchJSON(`/api/jobs/${encodeURIComponent(id)}`);
    if (!ok) {
      showJob(row, id, "failed", body.error ?? "api unreachable");
      return;
    }
    showJob(row, id, body.status, jobDetail(body));
    if (body.status === "done" || body.status === "failed") return;
    await sleep(1000);
  }
}

async function queueJob(event) {
  event.preventDefault();
  const input = $("job-input").value;
  const row = newJobItem();
  showJob(row, "new job", "queuing");
  $("jobs").prepend(row.item);

  const { ok, body } = await fetchJSON("/api/jobs", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ input }),
  });
  if (!ok) {
    showJob(row, "new job", "failed", body.error ?? "api unreachable");
    return;
  }
  $("job-input").value = "";
  trackJob(body.id, row);
}

// ---- Chat ----

// The conversation so far. Only the last few turns are sent: the model keeps
// 2048 tokens per conversation.
const conversation = [];
const turnsSent = 6;

function addBubble(role, text) {
  $("chat-empty").hidden = true;
  const bubble = document.createElement("p");
  bubble.className = `bubble ${role}`;
  bubble.textContent = text;
  $("chat-log").append(bubble);
  bubble.scrollIntoView({ block: "nearest" });
  return bubble;
}

// streamAnswer reads the api's server-sent events (OpenAI chat chunks) and
// appends each piece of the answer to the bubble. It returns the whole answer.
async function streamAnswer(res, bubble) {
  const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
  let buffer = "";
  let answer = "";
  for (;;) {
    const { value, done } = await reader.read();
    if (done) return answer;
    buffer += value;
    const lines = buffer.split("\n");
    buffer = lines.pop();
    for (const line of lines) {
      if (!line.startsWith("data: ") || line === "data: [DONE]") continue;
      const piece = JSON.parse(line.slice(6)).choices?.[0]?.delta?.content;
      if (piece) {
        answer += piece;
        bubble.classList.remove("typing");
        bubble.textContent = answer;
        bubble.scrollIntoView({ block: "nearest" });
      }
    }
  }
}

async function sendChat(event) {
  event?.preventDefault();
  const input = $("chat-input");
  const content = input.value.trim();
  if (!content || $("chat-send").disabled) return;
  input.value = "";
  fitInput();
  $("chat-send").disabled = true;
  conversation.push({ role: "user", content });
  addBubble("user", content);
  const bubble = addBubble("assistant", "");
  bubble.classList.add("typing");

  try {
    const res = await fetch("/api/chat", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ messages: conversation.slice(-turnsSent) }),
    });
    if (!res.ok) {
      const body = await res.json().catch(() => ({}));
      throw new Error(body.error?.message ?? body.error ?? `HTTP ${res.status}`);
    }
    const answer = await streamAnswer(res, bubble);
    conversation.push({ role: "assistant", content: answer });
  } catch (err) {
    conversation.pop(); // the model never answered this turn
    bubble.classList.remove("typing");
    bubble.textContent = `failed: ${err.message || "api unreachable"}`;
    bubble.classList.add("failed");
  } finally {
    $("chat-send").disabled = false;
    input.focus();
  }
}

function resetChat() {
  conversation.length = 0;
  for (const bubble of $("chat-log").querySelectorAll(".bubble")) bubble.remove();
  $("chat-empty").hidden = false;
  $("chat-input").focus();
}

// The message box grows with its text, up to the CSS max-height.
function fitInput() {
  const input = $("chat-input");
  input.style.height = "auto";
  input.style.height = `${input.scrollHeight}px`;
}

$("chat-form").addEventListener("submit", sendChat);
$("chat-input").addEventListener("input", fitInput);
$("chat-input").addEventListener("keydown", (event) => {
  if (event.key === "Enter" && !event.shiftKey && !event.isComposing) {
    event.preventDefault();
    sendChat();
  }
});
$("chat-reset").addEventListener("click", resetChat);
for (const chip of document.querySelectorAll(".chip")) {
  chip.addEventListener("click", () => {
    $("chat-input").value = chip.textContent;
    sendChat();
  });
}
$("job-form").addEventListener("submit", queueJob);
showEnvironment();
showApi();
