/**
 * One-way Jira -> Multica integration types.
 *
 * A workspace stores one connection per Jira site: the site URL, the Atlassian
 * account email, an encrypted API token, and the JQL that decides which tickets
 * become issues. A Jira key maps to one Multica issue for its lifetime, so a
 * changing ticket updates that issue instead of filing a new one.
 */

/** One row of the editable Jira-status -> Multica-status map. */
export interface JiraStatusMapping {
  jira_status_name: string;
  multica_status_key: string;
}

export interface JiraConnection {
  id: string;
  base_url: string;
  email: string;
  /** Whether a token is stored. The token itself is never returned. */
  has_token: boolean;
  jql: string;
  project_id?: string;
  assignee_type?: "member" | "agent" | string;
  assignee_id?: string;
  notify_webhook_url?: string;
  notify_agent_id?: string;
  initial_lookback_hours: number;
  poll_interval_minutes: number;
  /** paused | active | error */
  status: string;
  last_error?: string;
  last_polled_at?: string;
  status_map: JiraStatusMapping[];
}

export interface GetJiraConnectionResponse {
  /** Whether this deployment has MULTICA_JIRA_SECRET_KEY configured. */
  available?: boolean;
  /** Whether the deployment has the encryption key (same signal as available). */
  configured?: boolean;
  can_manage?: boolean;
  connection: JiraConnection | null;
}

export interface SaveJiraConnectionRequest {
  base_url: string;
  email: string;
  /** Blank on update keeps the stored token. */
  api_token?: string;
  jql?: string;
  project_id?: string;
  assignee_type?: "member" | "agent";
  assignee_id?: string;
  notify_webhook_url?: string;
  notify_agent_id?: string;
  initial_lookback_hours?: number;
  poll_interval_minutes?: number;
  status_map?: JiraStatusMapping[];
}

export interface SaveJiraConnectionResponse {
  connection: JiraConnection;
}

export interface SetJiraConnectionStatusRequest {
  status: "active" | "paused";
}

export interface TestJiraConnectionResponse {
  matched: number;
  jql: string;
  sample: string[];
}

/** A status Jira's own workflow defines, with its fixed category. */
export interface JiraStatus {
  name: string;
  /** new | indeterminate | done */
  category: string;
}

export interface ListJiraStatusesResponse {
  statuses: JiraStatus[];
  /** Suggested map built from the site's statuses: Done -> done, Resolved -> in_review. */
  defaults: JiraStatusMapping[];
}

export interface ValidateJiraWebhookRequest {
  url: string;
}

export interface ValidateJiraWebhookResponse {
  autopilot_id: string;
  autopilot_name: string;
  /** create_issue | run_only */
  execution_mode: string;
  /** False when the autopilot would file a new issue per delivery. */
  usable: boolean;
  assignee_type?: string;
  assignee_id?: string;
}
