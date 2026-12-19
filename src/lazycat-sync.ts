import type { DoneMap } from "jim-learn/kit"
import { course } from "./course"

/*
 * Lazycat port: mirror learning progress onto the box, per platform account.
 *
 * jim-learn/kit keeps progress in localStorage (key "ohmwork:done") and
 * exposes hooks on its ProgressStore. Here we add the box as the source of
 * truth via the small sync API (GET/PUT /api/progress) that server/main.go
 * serves, keyed by the X-HC-User-ID header lzc-ingress injects. Progress
 * therefore follows the user's Lazycat account across browsers and devices,
 * and survives reinstalls of the browser profile.
 *
 * When the API is unreachable (upstream-hosted site, offline, logged-out
 * public path) every fetch fails quietly and the app degrades to the kit's
 * plain localStorage behaviour — upstream is unaffected.
 */

const API_URL = "/api/progress"
const PUSH_DEBOUNCE_MS = 500

/** Merge two progress maps, keeping the newer timestamp per lesson. */
function mergeDone(a: DoneMap, b: DoneMap): DoneMap {
  const out: DoneMap = { ...a }
  for (const [k, v] of Object.entries(b)) {
    if (typeof v === "number" && v > (out[k] ?? 0)) out[k] = v
  }
  return out
}

let firstPullDone = false
async function pullFromServer() {
  if (typeof window === "undefined") return
  try {
    const res = await fetch(API_URL, { credentials: "same-origin" })
    if (!res.ok) return // 401 logged out / off the box: stay local-only
    const server = (await res.json()) as DoneMap
    const local = course.progress.readDoneSnapshot()
    course.progress.replaceProgress(mergeDone(server, local))
    // On the first pull, local data the server never saw (e.g. visits from
    // before the sync API existed, or made while offline) flows up.
    if (!firstPullDone && Object.keys(local).some((k) => !(k in server))) schedulePush()
    firstPullDone = true
  } catch {
    // offline or API absent: local copy still works
  }
}

let pushTimer: ReturnType<typeof setTimeout> | undefined
function schedulePush() {
  if (typeof window === "undefined") return
  if (pushTimer !== undefined) clearTimeout(pushTimer)
  pushTimer = setTimeout(pushToServer, PUSH_DEBOUNCE_MS)
}

async function pushToServer() {
  try {
    const res = await fetch(API_URL, {
      method: "PUT",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(course.progress.readDoneSnapshot()),
    })
    // The server returns the merged map; another device's newer entries
    // come back down here.
    if (res.ok) course.progress.replaceProgress((await res.json()) as DoneMap)
  } catch {
    // offline: next change retries; localStorage holds the data meanwhile
  }
}

if (typeof window !== "undefined") {
  course.progress.onLocalProgressChange(schedulePush)
  // Initial sync; also refresh when the tab regains focus so a second
  // device's progress shows up without a manual reload.
  void pullFromServer()
  window.addEventListener("focus", () => void pullFromServer())
}
