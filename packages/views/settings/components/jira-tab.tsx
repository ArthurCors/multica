"use client";

import { useEffect, useMemo, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import {
  AlertCircle,
  CircleCheck,
  Copy,
  Pause,
  Play,
  Plus,
  Trash2,
} from "@multica/ui/icons";
import { Button } from "@multica/ui/components/ui/button";
import { Input } from "@multica/ui/components/ui/input";
import { Textarea } from "@multica/ui/components/ui/textarea";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@multica/ui/components/ui/select";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@multica/ui/components/ui/alert-dialog";
import { useWorkspaceId } from "@multica/core/hooks";
import { api } from "@multica/core/api";
import { jiraConnectionOptions, jiraKeys, jiraStatusesOptions } from "@multica/core/jira";
import { issueStatusListOptions } from "@multica/core/issue-statuses";
import { projectListOptions } from "@multica/core/projects";
import { agentListOptions } from "@multica/core/workspace/queries";
import type { JiraStatusMapping } from "@multica/core/types";
import { useT } from "../../i18n";
import { SettingsCard, SettingsRow, SettingsSection, SettingsTab } from "./settings-layout";

/** The JQL a fresh connection starts with: the token owner's own tickets. */
const DEFAULT_JQL = "assignee = currentUser() ORDER BY updated ASC";

/**
 * One-way Jira connection: site, credentials, JQL, the status map, and the
 * webhook that re-runs an agent when the ticket content changes.
 *
 * Three cards, in the order a person sets them up: connect, decide what a Jira
 * status means here, then decide who reacts to a change. A connection is saved
 * paused, so saving the form cannot file issues before the user has seen the
 * JQL match anything; enabling is its own action.
 */
export function JiraTab() {
  const { t } = useT("settings");
  const wsId = useWorkspaceId();
  const qc = useQueryClient();

  const connectionQuery = useQuery(jiraConnectionOptions(wsId));
  const connection = connectionQuery.data?.connection ?? null;
  const available = connectionQuery.data?.available === true;
  const canManage = connectionQuery.data?.can_manage === true;

  const projectsQuery = useQuery({ ...projectListOptions(wsId), enabled: canManage });
  const agentsQuery = useQuery({ ...agentListOptions(wsId), enabled: canManage });
  const statusesQuery = useQuery({ ...issueStatusListOptions(wsId), enabled: canManage });
  // Jira's own status names, so the map's left column can suggest real values.
  // Fetched only once a connection exists to ask Jira with.
  const jiraStatusesQuery = useQuery({
    ...jiraStatusesOptions(wsId),
    enabled: canManage && !!connection,
  });

  const [baseUrl, setBaseUrl] = useState("");
  const [email, setEmail] = useState("");
  const [token, setToken] = useState("");
  const [jql, setJql] = useState(DEFAULT_JQL);
  const [projectId, setProjectId] = useState("");
  const [assigneeType, setAssigneeType] = useState("");
  const [assigneeId, setAssigneeId] = useState("");
  const [notifyWebhook, setNotifyWebhook] = useState("");
  const [notifyAgentId, setNotifyAgentId] = useState("");
  const [lookback, setLookback] = useState(24);
  const [pollMinutes, setPollMinutes] = useState(3);
  const [map, setMap] = useState<JiraStatusMapping[]>([]);

  const [saving, setSaving] = useState(false);
  const [testing, setTesting] = useState(false);
  const [testResult, setTestResult] = useState<string | null>(null);
  const [testError, setTestError] = useState<string | null>(null);
  const [webhookState, setWebhookState] = useState<
    | { kind: "idle" }
    | { kind: "checking" }
    | { kind: "ok"; name: string; mode: string; usable: boolean }
    | { kind: "error"; message: string }
  >({ kind: "idle" });
  const [disconnecting, setDisconnecting] = useState(false);

  // Hydrate the form once the stored connection arrives, and again when it
  // changes server-side (an enable/disable, or a save elsewhere).
  useEffect(() => {
    if (!connection) return;
    setBaseUrl(connection.base_url);
    setEmail(connection.email);
    setJql(connection.jql || DEFAULT_JQL);
    setProjectId(connection.project_id ?? "");
    setAssigneeType(connection.assignee_type ?? "");
    setAssigneeId(connection.assignee_id ?? "");
    setNotifyWebhook(connection.notify_webhook_url ?? "");
    setNotifyAgentId(connection.notify_agent_id ?? "");
    setLookback(connection.initial_lookback_hours || 24);
    setPollMinutes(connection.poll_interval_minutes || 3);
    setMap(connection.status_map ?? []);
    // The token is never returned; leaving it blank keeps the stored one.
    setToken("");
  }, [connection]);

  const statusOptions = useMemo(
    () => jiraStatusesQuery.data?.statuses ?? [],
    [jiraStatusesQuery.data],
  );
  const projects = useMemo(() => projectsQuery.data ?? [], [projectsQuery.data]);
  const agents = useMemo(
    () => (agentsQuery.data ?? []).filter((a) => !a.archived_at),
    [agentsQuery.data],
  );
  const multicaStatuses = useMemo(() => statusesQuery.data ?? [], [statusesQuery.data]);

  // The Select primitive renders its raw value unless it also gets a label map,
  // so each one declares its items alongside the rendered options.
  const projectItems = useMemo(
    () => [
      { value: "", label: t(($) => $.jira.project_none) },
      ...projects.map((p) => ({ value: p.id, label: p.title })),
    ],
    [projects, t],
  );
  const assigneeTypeItems = useMemo(
    () => [
      { value: "", label: t(($) => $.jira.assignee_none) },
      { value: "member", label: t(($) => $.jira.assignee_me) },
      { value: "agent", label: t(($) => $.jira.assignee_agent) },
    ],
    [t],
  );
  const agentItems = useMemo(
    () => [
      { value: "", label: t(($) => $.jira.agent_none) },
      ...agents.map((a) => ({ value: a.id, label: a.name })),
    ],
    [agents, t],
  );
  const multicaStatusItems = useMemo(
    () => multicaStatuses.map((s) => ({ value: s.key, label: s.name })),
    [multicaStatuses],
  );

  async function handleSave() {
    if (saving) return;
    if (!baseUrl.trim() || !email.trim()) {
      toast.error(t(($) => $.jira.errors.required));
      return;
    }
    if (!connection && !token.trim()) {
      toast.error(t(($) => $.jira.errors.token_required));
      return;
    }
    setSaving(true);
    try {
      await api.saveJiraConnection(wsId, {
        base_url: baseUrl.trim(),
        email: email.trim(),
        api_token: token.trim() || undefined,
        jql: jql.trim() || DEFAULT_JQL,
        project_id: projectId || undefined,
        assignee_type: assigneeType === "member" || assigneeType === "agent" ? assigneeType : undefined,
        assignee_id: assigneeType ? assigneeId || undefined : undefined,
        notify_webhook_url: notifyWebhook.trim() || undefined,
        notify_agent_id: notifyAgentId || undefined,
        initial_lookback_hours: lookback,
        poll_interval_minutes: pollMinutes,
        status_map: map,
      });
      await qc.invalidateQueries({ queryKey: jiraKeys.connection(wsId) });
      setToken("");
      toast.success(t(($) => $.jira.toast_saved));
    } catch (e) {
      toast.error(e instanceof Error ? e.message : t(($) => $.jira.toast_save_failed));
    } finally {
      setSaving(false);
    }
  }

  async function handleTest() {
    if (testing) return;
    setTesting(true);
    setTestResult(null);
    setTestError(null);
    try {
      const res = await api.testJiraConnection(wsId);
      setTestResult(
        res.matched === 0
          ? t(($) => $.jira.test_no_match)
          : t(($) => $.jira.test_matched, { count: res.matched, sample: res.sample.join(", ") }),
      );
    } catch (e) {
      setTestError(e instanceof Error ? e.message : t(($) => $.jira.errors.test_failed));
    } finally {
      setTesting(false);
    }
  }

  async function handleStatusToggle(next: "active" | "paused") {
    try {
      await api.setJiraConnectionStatus(wsId, { status: next });
      await qc.invalidateQueries({ queryKey: jiraKeys.connection(wsId) });
      toast.success(
        next === "active"
          ? t(($) => $.jira.toast_enabled)
          : t(($) => $.jira.toast_disabled),
      );
    } catch (e) {
      toast.error(e instanceof Error ? e.message : t(($) => $.jira.toast_toggle_failed));
    }
  }

  async function handleCheckWebhook() {
    if (!notifyWebhook.trim()) return;
    setWebhookState({ kind: "checking" });
    try {
      const res = await api.validateJiraWebhook(wsId, notifyWebhook.trim());
      setWebhookState({
        kind: "ok",
        name: res.autopilot_name,
        mode: res.execution_mode,
        usable: res.usable,
      });
    } catch (e) {
      setWebhookState({
        kind: "error",
        message: e instanceof Error ? e.message : t(($) => $.jira.errors.webhook_check_failed),
      });
    }
  }

  async function handleLoadDefaults() {
    try {
      const res = await api.listJiraStatuses(wsId);
      setMap(res.defaults);
      await qc.invalidateQueries({ queryKey: jiraKeys.statuses(wsId) });
      toast.success(t(($) => $.jira.toast_defaults_loaded));
    } catch (e) {
      toast.error(e instanceof Error ? e.message : t(($) => $.jira.errors.load_statuses_failed));
    }
  }

  async function handleDisconnect() {
    try {
      await api.deleteJiraConnection(wsId);
      await qc.invalidateQueries({ queryKey: jiraKeys.connection(wsId) });
      setDisconnecting(false);
      toast.success(t(($) => $.jira.toast_disconnected));
    } catch (e) {
      toast.error(e instanceof Error ? e.message : t(($) => $.jira.toast_disconnect_failed));
    }
  }

  async function copyWebhookUrl() {
    try {
      await navigator.clipboard.writeText(notifyWebhook.trim());
      toast.success(t(($) => $.jira.copied));
    } catch {
      toast.error(t(($) => $.jira.copy_failed));
    }
  }

  if (connectionQuery.isPending) {
    return (
      <SettingsTab title={t(($) => $.page.tabs.jira)} scope="workspace">
        <SettingsCard>
          <SettingsRow label={t(($) => $.jira.loading)}>{null}</SettingsRow>
        </SettingsCard>
      </SettingsTab>
    );
  }

  if (!available) {
    return (
      <SettingsTab title={t(($) => $.page.tabs.jira)} scope="workspace">
        <SettingsCard>
          <SettingsRow label={t(($) => $.jira.not_configured)}>
            <code className="rounded-xs bg-muted px-1 py-0.5 text-micro">
              MULTICA_JIRA_SECRET_KEY
            </code>
          </SettingsRow>
        </SettingsCard>
      </SettingsTab>
    );
  }

  const isActive = connection?.status === "active";

  return (
    <SettingsTab title={t(($) => $.page.tabs.jira)} scope="workspace">
      <SettingsSection
        title={t(($) => $.jira.connection_title)}
        description={t(($) => $.jira.connection_description)}
        scope="workspace"
        action={
          connection ? (
            <span className="flex items-center gap-2">
              <Button
                size="sm"
                variant={isActive ? "outline" : "default"}
                disabled={!canManage}
                onClick={() => void handleStatusToggle(isActive ? "paused" : "active")}
              >
                {isActive ? <Pause className="size-3.5" /> : <Play className="size-3.5" />}
                {isActive ? t(($) => $.jira.pause) : t(($) => $.jira.enable)}
              </Button>
            </span>
          ) : null
        }
      >
        <SettingsCard>
          <SettingsRow
            label={t(($) => $.jira.site_label)}
            description={t(($) => $.jira.site_hint)}
            size="text"
            align="start"
          >
            <Input
              value={baseUrl}
              onChange={(e) => setBaseUrl(e.target.value)}
              placeholder="https://example.atlassian.net"
              disabled={!canManage}
              autoComplete="off"
            />
          </SettingsRow>
          <SettingsRow
            label={t(($) => $.jira.email_label)}
            description={t(($) => $.jira.email_hint)}
            size="text"
            align="start"
          >
            <Input
              value={email}
              onChange={(e) => setEmail(e.target.value)}
              // A format example, not UI copy: the local part is the user's own.
              // eslint-disable-next-line no-restricted-syntax -- technical example value
              placeholder="you@example.com"
              disabled={!canManage}
              autoComplete="off"
            />
          </SettingsRow>
          <SettingsRow
            label={t(($) => $.jira.token_label)}
            description={
              connection?.has_token
                ? t(($) => $.jira.token_saved_hint)
                : t(($) => $.jira.token_hint)
            }
            size="text"
            align="start"
          >
            <Input
              type="password"
              value={token}
              onChange={(e) => setToken(e.target.value)}
              placeholder={connection?.has_token ? t(($) => $.jira.token_placeholder_saved) : ""}
              disabled={!canManage}
              autoComplete="new-password"
            />
          </SettingsRow>
          <SettingsRow
            label={t(($) => $.jira.jql_label)}
            description={t(($) => $.jira.jql_hint)}
            size="text"
            align="start"
          >
            <Textarea
              value={jql}
              onChange={(e) => setJql(e.target.value)}
              rows={3}
              disabled={!canManage}
              spellCheck={false}
            />
          </SettingsRow>
          <SettingsRow
            label={t(($) => $.jira.project_label)}
            description={t(($) => $.jira.project_hint)}
            size="select-wide"
            align="start"
          >
            <Select
              items={projectItems}
              value={projectId}
              onValueChange={(v) => setProjectId(v ?? "")}
              disabled={!canManage}
            >
              <SelectTrigger>
                <SelectValue placeholder={t(($) => $.jira.project_placeholder)} />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="">{t(($) => $.jira.project_none)}</SelectItem>
                {projects.map((p) => (
                  <SelectItem key={p.id} value={p.id}>
                    {p.title}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </SettingsRow>
          <SettingsRow
            label={t(($) => $.jira.assignee_label)}
            description={t(($) => $.jira.assignee_hint)}
            size="select-wide"
            align="start"
          >
            <div className="flex flex-col gap-2">
              <Select
                items={assigneeTypeItems}
                value={assigneeType}
                onValueChange={(v) => {
                  setAssigneeType(v ?? "");
                  setAssigneeId("");
                }}
                disabled={!canManage}
              >
                <SelectTrigger>
                  <SelectValue placeholder={t(($) => $.jira.assignee_none)} />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="">{t(($) => $.jira.assignee_none)}</SelectItem>
                  <SelectItem value="member">{t(($) => $.jira.assignee_me)}</SelectItem>
                  <SelectItem value="agent">{t(($) => $.jira.assignee_agent)}</SelectItem>
                </SelectContent>
              </Select>
              {assigneeType === "agent" ? (
                <Select
                  items={agentItems}
                  value={assigneeId}
                  onValueChange={(v) => setAssigneeId(v ?? "")}
                  disabled={!canManage}
                >
                  <SelectTrigger>
                    <SelectValue placeholder={t(($) => $.jira.agent_placeholder)} />
                  </SelectTrigger>
                  <SelectContent>
                    {agents.map((a) => (
                      <SelectItem key={a.id} value={a.id}>
                        {a.name}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              ) : null}
            </div>
          </SettingsRow>
          <SettingsRow
            label={t(($) => $.jira.lookback_label)}
            description={t(($) => $.jira.lookback_hint)}
            size="code"
            align="start"
          >
            <Input
              type="number"
              min={1}
              max={720}
              value={lookback}
              onChange={(e) => setLookback(Number(e.target.value) || 24)}
              disabled={!canManage}
            />
          </SettingsRow>
          <SettingsRow
            label={t(($) => $.jira.poll_label)}
            description={t(($) => $.jira.poll_hint)}
            size="code"
            align="start"
          >
            <Input
              type="number"
              min={1}
              max={1440}
              value={pollMinutes}
              onChange={(e) => setPollMinutes(Number(e.target.value) || 3)}
              disabled={!canManage}
            />
          </SettingsRow>
          <SettingsRow
            label={t(($) => $.jira.status_row_label)}
            description={
              connection
                ? connection.last_error
                  ? connection.last_error
                  : connection.status === "active"
                    ? t(($) => $.jira.status_active_hint)
                    : t(($) => $.jira.status_paused_hint)
                : t(($) => $.jira.status_new_hint)
            }
          >
            <span className="flex items-center gap-2">
              {connection ? (
                <>
                  <span
                    className={
                      connection.status === "active"
                        ? "text-caption text-success-foreground"
                        : connection.status === "error"
                          ? "text-caption text-destructive"
                          : "text-caption text-muted-foreground"
                    }
                  >
                    {connection.status === "active"
                      ? t(($) => $.jira.status_active)
                      : connection.status === "error"
                        ? t(($) => $.jira.status_error)
                        : t(($) => $.jira.status_paused)}
                  </span>
                  <Button size="xs" variant="ghost" onClick={() => setDisconnecting(true)} disabled={!canManage}>
                    {t(($) => $.jira.disconnect)}
                  </Button>
                </>
              ) : (
                <span className="text-caption text-muted-foreground">
                  {t(($) => $.jira.status_not_connected)}
                </span>
              )}
            </span>
          </SettingsRow>
          <SettingsRow label="" description={undefined}>
            <span className="flex items-center gap-2">
              <Button size="sm" onClick={() => void handleSave()} disabled={!canManage || saving}>
                {saving ? t(($) => $.jira.saving) : t(($) => $.jira.save)}
              </Button>
              <Button
                size="sm"
                variant="outline"
                onClick={() => void handleTest()}
                disabled={!connection || testing}
              >
                {testing ? t(($) => $.jira.testing) : t(($) => $.jira.test)}
              </Button>
            </span>
            {testResult ? (
              <span className="text-caption text-muted-foreground">{testResult}</span>
            ) : null}
            {testError ? (
              <span className="text-caption text-destructive">{testError}</span>
            ) : null}
          </SettingsRow>
        </SettingsCard>
      </SettingsSection>

      <SettingsSection
        title={t(($) => $.jira.map_title)}
        description={t(($) => $.jira.map_description)}
        action={
          connection ? (
            <Button size="xs" variant="outline" onClick={() => void handleLoadDefaults()} disabled={!canManage}>
              {t(($) => $.jira.load_defaults)}
            </Button>
          ) : null
        }
      >
        <SettingsCard>
          <div className="flex flex-col gap-3 px-4 py-3.5">
            {map.length === 0 ? (
              <p className="text-caption text-muted-foreground">{t(($) => $.jira.map_empty)}</p>
            ) : (
              map.map((row, i) => (
                <div key={`${row.jira_status_name}-${i}`} className="flex flex-wrap items-center gap-2">
                  <Input
                    className="min-w-40 flex-1"
                    value={row.jira_status_name}
                    onChange={(e) =>
                      setMap((prev) =>
                        prev.map((m, j) => (j === i ? { ...m, jira_status_name: e.target.value } : m)),
                      )
                    }
                    placeholder={statusOptions[i]?.name ?? t(($) => $.jira.map_jira_placeholder)}
                    disabled={!canManage}
                    list="jira-status-options"
                  />
                  <span className="text-caption text-muted-foreground">→</span>
                  <Select
                    items={multicaStatusItems}
                    value={row.multica_status_key}
                    onValueChange={(v) =>
                      setMap((prev) =>
                        prev.map((m, j) =>
                          j === i ? { ...m, multica_status_key: v ?? "" } : m,
                        ),
                      )
                    }
                    disabled={!canManage}
                  >
                    <SelectTrigger className="min-w-40">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      {multicaStatuses.map((s) => (
                        <SelectItem key={s.key} value={s.key}>
                          {s.name}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                  <Button
                    size="icon-sm"
                    variant="ghost"
                    aria-label={t(($) => $.jira.map_remove)}
                    onClick={() => setMap((prev) => prev.filter((_, j) => j !== i))}
                    disabled={!canManage}
                  >
                    <Trash2 className="size-4" />
                  </Button>
                </div>
              ))
            )}
            <datalist id="jira-status-options">
              {statusOptions.map((s) => (
                <option key={s.name} value={s.name} />
              ))}
            </datalist>
            <div>
              <Button
                size="xs"
                variant="outline"
                onClick={() => setMap((prev) => [...prev, { jira_status_name: "", multica_status_key: "done" }])}
                disabled={!canManage}
              >
                <Plus className="size-3.5" />
                {t(($) => $.jira.map_add)}
              </Button>
            </div>
          </div>
        </SettingsCard>
      </SettingsSection>

      <SettingsSection
        title={t(($) => $.jira.notify_title)}
        description={t(($) => $.jira.notify_description)}
      >
        <SettingsCard>
          <SettingsRow
            label={t(($) => $.jira.webhook_label)}
            description={t(($) => $.jira.webhook_hint)}
            size="text"
            align="start"
          >
            <div className="flex flex-col gap-2">
              <div className="flex items-center gap-2">
                <Input
                  value={notifyWebhook}
                  onChange={(e) => {
                    setNotifyWebhook(e.target.value);
                    setWebhookState({ kind: "idle" });
                  }}
                  placeholder="https://.../api/webhooks/autopilots/awt_..."
                  disabled={!canManage}
                  autoComplete="off"
                  spellCheck={false}
                />
                <Button
                  size="icon-sm"
                  variant="ghost"
                  aria-label={t(($) => $.jira.copy)}
                  onClick={() => void copyWebhookUrl()}
                >
                  <Copy className="size-4" />
                </Button>
                <Button
                  size="sm"
                  variant="outline"
                  onClick={() => void handleCheckWebhook()}
                  disabled={!notifyWebhook.trim() || webhookState.kind === "checking"}
                >
                  {webhookState.kind === "checking"
                    ? t(($) => $.jira.webhook_checking)
                    : t(($) => $.jira.webhook_check)}
                </Button>
              </div>
              {webhookState.kind === "ok" ? (
                webhookState.usable ? (
                  <span className="flex items-center gap-1.5 text-caption text-success-foreground">
                    <CircleCheck className="size-3.5" />
                    {t(($) => $.jira.webhook_ok, {
                      name: webhookState.name,
                      mode: webhookState.mode,
                    })}
                  </span>
                ) : (
                  <span className="flex items-start gap-1.5 text-caption text-destructive">
                    <AlertCircle className="mt-0.5 size-3.5 shrink-0" />
                    {t(($) => $.jira.webhook_wrong_mode, {
                      name: webhookState.name,
                      mode: webhookState.mode,
                    })}
                  </span>
                )
              ) : null}
              {webhookState.kind === "error" ? (
                <span className="flex items-start gap-1.5 text-caption text-destructive">
                  <AlertCircle className="mt-0.5 size-3.5 shrink-0" />
                  {webhookState.message}
                </span>
              ) : null}
            </div>
          </SettingsRow>
          <SettingsRow
            label={t(($) => $.jira.notify_agent_label)}
            description={t(($) => $.jira.notify_agent_hint)}
            size="select-wide"
            align="start"
          >
            <Select
              items={agentItems}
              value={notifyAgentId}
              onValueChange={(v) => setNotifyAgentId(v ?? "")}
              disabled={!canManage}
            >
              <SelectTrigger>
                <SelectValue placeholder={t(($) => $.jira.agent_placeholder)} />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="">{t(($) => $.jira.agent_none)}</SelectItem>
                {agents.map((a) => (
                  <SelectItem key={a.id} value={a.id}>
                    {a.name}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </SettingsRow>
        </SettingsCard>
      </SettingsSection>

      <AlertDialog open={disconnecting} onOpenChange={setDisconnecting}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{t(($) => $.jira.disconnect_title)}</AlertDialogTitle>
            <AlertDialogDescription>{t(($) => $.jira.disconnect_description)}</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>{t(($) => $.jira.disconnect_cancel)}</AlertDialogCancel>
            <AlertDialogAction onClick={() => void handleDisconnect()}>
              {t(($) => $.jira.disconnect)}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </SettingsTab>
  );
}
