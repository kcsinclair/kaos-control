<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->

<script setup lang="ts">
import { computed, ref } from 'vue'
import { RouterLink } from 'vue-router'
import type { ArtifactDetail, GraphEdge, GraphNode } from '@/types/api'
import { edgeLabel } from '@/components/map/graphConstants'
import { resolveEdgeTargets } from '@/lib/resolveEdges'
import { formatShortDate, formatFullDateTime } from '@/composables/useFormatDate'
import { isArchitecturePath } from '@/utils/architecturePath'
import { useQueueStore } from '@/stores/queue'
import ArtifactRunHistory from './ArtifactRunHistory.vue'
import RunDetailModal from '@/components/agent/RunDetailModal.vue'
import StatusDropdown from './StatusDropdown.vue'
import PriorityDropdown from './PriorityDropdown.vue'
import ReleaseDropdown from './ReleaseDropdown.vue'
import RiceEditor from './RiceEditor.vue'
import { formatRice, riceScore, type RiceComponents } from '@/lib/rice'

const props = defineProps<{
  artifact: ArtifactDetail
  project?: string
  targetPath?: string
  edges?: GraphEdge[]
  nodes?: GraphNode[]
  readonly?: boolean
}>()

const queueStore = useQueueStore()

// Whether this artifact currently has an agent run queued or running against
// it — derived from the live queue snapshot (same source QueueWorkButton
// uses) rather than the artifact's `status` field, so it stays accurate
// regardless of which lifecycle status the artifact is in.
const queuedState = computed<'running' | 'queued' | null>(() => {
  if (!props.project) return null
  const { running, pending } = queueStore.snapshot
  if (running && running.project === props.project && running.artifact_path === props.artifact.path) {
    return 'running'
  }
  if (pending.some((j) => j.project === props.project && j.artifact_path === props.artifact.path)) {
    return 'queued'
  }
  return null
})

const emit = defineEmits<{
  transitioned: [newStatus: string]
  priorityChanged: [newPriority: string]
  releaseChanged: [newRelease: string | null]
  riceChanged: [components: RiceComponents]
  error: [message: string]
}>()

const isRiceType = computed(() => props.artifact.type === 'idea' || props.artifact.type === 'defect')

const resolvedEdges = computed(() =>
  resolveEdgeTargets(props.edges ?? [], props.nodes ?? [])
)

const inbound = computed(() =>
  resolvedEdges.value.filter((e) => e.target === props.artifact.path)
)
const outbound = computed(() =>
  resolvedEdges.value.filter((e) => e.source === props.artifact.path)
)

const selectedRunId = ref<string | null>(null)

// Files under lifecycle/architecture/ are standing reference artefacts with no
// lineage/-N index (FR-19/FR-20) — the Lineage row would otherwise show a
// permanent "missing value" placeholder for every one of them.
const isArchZone = computed(() => isArchitecturePath(props.artifact.path))

function fmt(v: string | undefined): string {
  if (!v) return '—'
  return v
}

</script>

<template>
  <aside class="fm-panel">
    <h3 class="fm-title">Details</h3>
    <dl class="fm-list">
      <div class="fm-row">
        <dt>Status</dt>
        <dd>
          <StatusDropdown
            v-if="project && targetPath"
            :project="project"
            :path="targetPath"
            :status="artifact.status"
            @transitioned="emit('transitioned', $event)"
            @error="emit('error', $event)"
          />
          <span v-else class="badge" :data-status="artifact.status">{{ fmt(artifact.status) }}</span>
          <span
            v-if="queuedState"
            class="agent-status-pill"
            :data-status="queuedState"
          >{{ queuedState === 'running' ? 'Agent Running' : 'Queued for Agent' }}</span>
        </dd>
      </div>
      <div class="fm-row">
        <dt>Priority</dt>
        <dd>
          <PriorityDropdown
            v-if="project && targetPath"
            :project="project"
            :path="targetPath"
            :priority="artifact.frontmatter?.priority || 'normal'"
            :readonly="readonly"
            @changed="emit('priorityChanged', $event)"
            @error="emit('error', $event)"
          />
          <span
            v-else
            class="priority-badge-static"
          >{{ artifact.frontmatter?.priority || 'normal' }}</span>
        </dd>
      </div>
      <div class="fm-row">
        <dt>Release</dt>
        <dd>
          <ReleaseDropdown
            v-if="project && targetPath"
            :project="project"
            :path="targetPath"
            :release="artifact.frontmatter?.release ?? null"
            :readonly="readonly"
            @changed="emit('releaseChanged', $event)"
            @error="emit('error', $event)"
          />
          <span v-else class="release-badge-static" :class="{ 'release-badge-static--none': !artifact.frontmatter?.release }">
            {{ artifact.frontmatter?.release ?? 'None' }}
          </span>
        </dd>
      </div>
      <div class="fm-row" v-if="isRiceType">
        <dt>RICE</dt>
        <dd>
          <RiceEditor
            v-if="project && targetPath"
            :project="project"
            :path="targetPath"
            :type="artifact.type"
            :frontmatter="artifact.frontmatter"
            :readonly="readonly"
            @changed="emit('riceChanged', $event)"
            @error="emit('error', $event)"
          />
          <span v-else class="rice-badge-static">{{ formatRice(riceScore(artifact.frontmatter)) }}</span>
        </dd>
      </div>
      <div class="fm-row">
        <dt>Type</dt>
        <dd>{{ fmt(artifact.type) }}</dd>
      </div>
      <div class="fm-row">
        <dt>Stage</dt>
        <dd>{{ fmt(artifact.stage) }}</dd>
      </div>
      <div class="fm-row" v-if="!isArchZone">
        <dt>Lineage</dt>
        <dd>{{ fmt(artifact.lineage) }}</dd>
      </div>
      <div class="fm-row" v-if="artifact.frontmatter.parent">
        <dt>Parent</dt>
        <dd class="mono">{{ artifact.frontmatter.parent }}</dd>
      </div>
      <div class="fm-row" v-if="artifact.frontmatter.labels?.length">
        <dt>Labels</dt>
        <dd>
          <span v-for="l in artifact.frontmatter.labels" :key="l" class="tag">{{ l }}</span>
        </dd>
      </div>
      <div class="fm-row" v-if="artifact.frontmatter.assignees?.length">
        <dt>Assignees</dt>
        <dd>
          <div v-for="a in artifact.frontmatter.assignees" :key="a.who" class="assignee">
            <span class="assignee-role">{{ a.role }}</span>
            <span>{{ a.who }}</span>
          </div>
        </dd>
      </div>
      <div class="fm-row" v-if="artifact.frontmatter.depends_on?.length">
        <dt>Depends on</dt>
        <dd class="mono-list">
          <div v-for="d in artifact.frontmatter.depends_on" :key="d">{{ d }}</div>
        </dd>
      </div>
      <div class="fm-row" v-if="artifact.frontmatter.blocks?.length">
        <dt>Blocks</dt>
        <dd class="mono-list">
          <div v-for="b in artifact.frontmatter.blocks" :key="b">{{ b }}</div>
        </dd>
      </div>
      <div class="fm-row" v-if="artifact.frontmatter.sprint">
        <dt>Sprint</dt>
        <dd>{{ artifact.frontmatter.sprint }}</dd>
      </div>
      <div class="fm-row" v-if="artifact.created">
        <dt>Created</dt>
        <dd>
          <span class="date-tip" :title="formatFullDateTime(artifact.created)">
            {{ formatShortDate(artifact.created) }}
          </span>
        </dd>
      </div>
      <div class="fm-row">
        <dt>Modified</dt>
        <dd>
          <span class="date-tip" :title="formatFullDateTime(artifact.mtime)">
            {{ formatShortDate(artifact.mtime) }}
          </span>
        </dd>
      </div>
    </dl>

    <ArtifactRunHistory
      v-if="project && targetPath"
      :project="project"
      :target-path="targetPath"
      @select-run="selectedRunId = $event"
    />

    <RunDetailModal
      v-if="selectedRunId && project"
      :project="project"
      :run-id="selectedRunId"
      @close="selectedRunId = null"
    />

    <div v-if="outbound.length || inbound.length" class="rel-section">
      <h3 class="fm-title">Relationships</h3>
      <div v-if="outbound.length" class="rel-group">
        <div class="rel-group-label">Outbound</div>
        <div v-for="e in outbound" :key="e.target + e.kind" class="rel-item">
          <span class="rel-kind">{{ edgeLabel(e.kind, 'outbound') }}</span>
          <RouterLink
            v-if="project"
            :to="`/p/${project}/artifacts/${e.target}`"
            class="rel-path rel-path-link"
            :aria-label="`${edgeLabel(e.kind, 'outbound')} ${e.target}`"
          >{{ e.target }}</RouterLink>
          <span v-else class="rel-path">{{ e.target }}</span>
        </div>
      </div>
      <div v-if="inbound.length" class="rel-group">
        <div class="rel-group-label">Inbound</div>
        <div v-for="e in inbound" :key="e.source + e.kind" class="rel-item">
          <span class="rel-kind">{{ edgeLabel(e.kind, 'inbound') }}</span>
          <RouterLink
            v-if="project"
            :to="`/p/${project}/artifacts/${e.source}`"
            class="rel-path rel-path-link"
            :aria-label="`${edgeLabel(e.kind, 'inbound')} ${e.source}`"
          >{{ e.source }}</RouterLink>
          <span v-else class="rel-path">{{ e.source }}</span>
        </div>
      </div>
    </div>
  </aside>
</template>

<style scoped>
.fm-panel {
  width: 220px;
  flex-shrink: 0;
  background: var(--color-surface);
  border-left: 1px solid var(--color-border);
  padding: var(--space-4);
  overflow-y: auto;
}
.fm-title {
  font-size: var(--text-sm);
  font-weight: 600;
  text-transform: uppercase;
  letter-spacing: 0.05em;
  color: var(--color-text-muted);
  margin: 0 0 var(--space-3);
}
.fm-list {
  display: flex;
  flex-direction: column;
  gap: var(--space-3);
  margin: 0;
}
.fm-row {
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.fm-row dt {
  font-size: 11px;
  font-weight: 600;
  text-transform: uppercase;
  letter-spacing: 0.04em;
  color: var(--color-text-muted);
}
.fm-row dd {
  margin: 0;
  font-size: var(--text-sm);
  color: var(--color-text);
}
/* Fallback badge for when project/path props are absent (StatusDropdown not rendered) */
.badge {
  display: inline-block;
  padding: 1px 8px;
  border-radius: 99px;
  font-size: 11px;
  font-weight: 500;
  background: var(--color-border);
  color: var(--color-text);
}
.badge[data-status="raw"]            { background: #f1f5f9; color: #475569; }
.badge[data-status="draft"]          { background: #f3f4f6; color: #374151; }
.badge[data-status="clarifying"]     { background: #ede9fe; color: #5b21b6; }
.badge[data-status="planning"]       { background: #fef3c7; color: #92400e; }
.badge[data-status="in-development"] { background: #dbeafe; color: #1e40af; }
.badge[data-status="in-qa"]          { background: #ede9fe; color: #6d28d9; }
.badge[data-status="approved"]       { background: #d1fae5; color: #065f46; }
.badge[data-status="done"]           { background: #bbf7d0; color: #14532d; }
.badge[data-status="blocked"]        { background: #fee2e2; color: #991b1b; }
.badge[data-status="rejected"]       { background: #fef2f2; color: #b91c1c; }
.badge[data-status="abandoned"]      { background: #f3f4f6; color: #6b7280; }
.badge[data-status="in-progress"]    { background: #fef3c7; color: #92400e; }
@media (prefers-color-scheme: dark) {
  .badge[data-status="raw"]            { background: #1e293b; color: #cbd5e1; }
  .badge[data-status="draft"]          { background: #374151; color: #d1d5db; }
  .badge[data-status="clarifying"]     { background: #3b2f6e; color: #c4b5fd; }
  .badge[data-status="planning"]       { background: #422006; color: #fcd34d; }
  .badge[data-status="in-development"] { background: #1e3a5f; color: #93c5fd; }
  .badge[data-status="in-qa"]          { background: #2e1065; color: #c4b5fd; }
  .badge[data-status="approved"]       { background: #064e3b; color: #6ee7b7; }
  .badge[data-status="done"]           { background: #052e16; color: #4ade80; }
  .badge[data-status="blocked"]        { background: #7f1d1d; color: #fca5a5; }
  .badge[data-status="rejected"]       { background: #7f1d1d; color: #fca5a5; }
  .badge[data-status="abandoned"]      { background: #1f2937; color: #9ca3af; }
  .badge[data-status="in-progress"]    { background: #422006; color: #fcd34d; }
}
.agent-status-pill {
  display: inline-block;
  padding: 1px 8px;
  border-radius: 99px;
  font-size: 11px;
  font-weight: 500;
  white-space: nowrap;
  margin-left: var(--space-2);
}
.agent-status-pill[data-status="running"] {
  background: var(--badge-in-progress-bg);
  color: var(--badge-in-progress-text);
  animation: pulse 1.8s ease-in-out infinite;
}
.agent-status-pill[data-status="queued"] {
  background: var(--badge-planning-bg);
  color: var(--badge-planning-text);
}
@keyframes pulse {
  0%, 100% { opacity: 1; }
  50%       { opacity: 0.55; }
}

/* Static release badge shown when project/targetPath are absent */
.release-badge-static {
  display: inline-block;
  padding: 1px 8px;
  border-radius: 99px;
  border: 1px solid var(--color-border);
  font-size: 11px;
  font-weight: 500;
  background: var(--color-surface-raised, rgba(0, 0, 0, 0.04));
  color: var(--color-text);
}
.release-badge-static--none {
  color: var(--color-text-muted);
  font-style: italic;
}

/* Static RICE badge shown when project/targetPath are absent */
.rice-badge-static {
  display: inline-block;
  padding: 1px 8px;
  border-radius: 99px;
  border: 1px solid var(--color-border);
  font-size: 11px;
  font-weight: 500;
  font-variant-numeric: tabular-nums;
  background: var(--color-surface-raised, rgba(0, 0, 0, 0.04));
  color: var(--color-text);
}

/* Static priority badge shown when project/targetPath are absent */
.priority-badge-static {
  display: inline-block;
  padding: 1px 8px;
  border-radius: 99px;
  border: 1px solid var(--color-border);
  font-size: 11px;
  font-weight: 500;
  background: var(--color-border);
  color: var(--color-text);
}
.tag {
  display: inline-block;
  background: var(--color-border);
  border-radius: 4px;
  padding: 1px 6px;
  font-size: 11px;
  margin-right: 4px;
  margin-bottom: 2px;
}
.mono { font-family: monospace; font-size: 12px; }
.mono-list { font-family: monospace; font-size: 12px; display: flex; flex-direction: column; gap: 2px; }
.assignee { display: flex; gap: var(--space-2); align-items: baseline; }
.assignee-role { font-size: 11px; color: var(--color-text-muted); }
.date-tip { cursor: default; }
.rel-section {
  margin-top: var(--space-4);
  border-top: 1px solid var(--color-border);
  padding-top: var(--space-4);
}
.rel-group {
  display: flex;
  flex-direction: column;
  gap: 2px;
  margin-bottom: var(--space-3);
}
.rel-group-label {
  font-size: 11px;
  font-weight: 600;
  text-transform: uppercase;
  letter-spacing: 0.04em;
  color: var(--color-text-muted);
  margin-bottom: 2px;
}
.rel-item {
  display: flex;
  flex-direction: column;
  gap: 1px;
  padding: var(--space-1) 0;
}
.rel-kind {
  font-size: 10px;
  color: var(--color-text-muted);
  text-transform: uppercase;
  letter-spacing: 0.04em;
}
.rel-path {
  font-family: monospace;
  font-size: 11px;
  color: var(--color-text);
  word-break: break-all;
}
.rel-path-link {
  cursor: pointer;
  text-decoration: none;
  color: inherit;
}
.rel-path-link:hover {
  color: var(--link-highlight, #60a5fa);
  text-decoration: underline;
}
.rel-path-link:focus-visible {
  outline: 2px solid var(--link-highlight, #60a5fa);
  outline-offset: 2px;
}
</style>
