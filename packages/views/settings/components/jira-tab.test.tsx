import type { ReactNode } from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { I18nProvider } from "@multica/core/i18n/react";
import enCommon from "../../locales/en/common.json";
import enSettings from "../../locales/en/settings.json";

const mockSave = vi.hoisted(() => vi.fn());
const mockTest = vi.hoisted(() => vi.fn());
const mockValidateWebhook = vi.hoisted(() => vi.fn());
const mockDelete = vi.hoisted(() => vi.fn());
const mockInvalidate = vi.hoisted(() => vi.fn());

type ConnectionRef = {
  available: boolean;
  configured: boolean;
  can_manage: boolean;
  connection: null | {
    id: string;
    base_url: string;
    email: string;
    has_token: boolean;
    jql: string;
    initial_lookback_hours: number;
    poll_interval_minutes: number;
    status: string;
    status_map: { jira_status_name: string; multica_status_key: string }[];
  };
};

const connectionRef = vi.hoisted(() => ({
  current: {
    available: true,
    configured: true,
    can_manage: true,
    connection: null as ConnectionRef["connection"],
  } as ConnectionRef,
}));

vi.mock("@tanstack/react-query", () => ({
  useQuery: (opts: { queryKey: unknown[] }) => {
    const key = JSON.stringify(opts.queryKey);
    if (key.includes("jira")) {
      return { data: connectionRef.current, isPending: false };
    }
    if (key.includes("statuses")) {
      return {
        data: [
          { id: "s1", key: "done", name: "Done" },
          { id: "s2", key: "in_review", name: "In Review" },
        ],
      };
    }
    return { data: [] };
  },
  useQueryClient: () => ({ setQueryData: vi.fn(), invalidateQueries: mockInvalidate }),
  queryOptions: <T,>(opts: T) => opts,
}));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "workspace-1" }));
vi.mock("@multica/core/jira", () => ({
  jiraConnectionOptions: () => ({ queryKey: ["jira", "workspace-1", "connection"] }),
  jiraStatusesOptions: () => ({ queryKey: ["jira", "workspace-1", "statuses"] }),
  jiraKeys: { connection: () => ["jira", "workspace-1", "connection"] },
}));
vi.mock("@multica/core/issue-statuses", () => ({
  issueStatusListOptions: () => ({ queryKey: ["issue-statuses"] }),
}));
vi.mock("@multica/core/projects", () => ({
  projectListOptions: () => ({ queryKey: ["projects"] }),
}));
vi.mock("@multica/core/workspace/queries", () => ({
  agentListOptions: () => ({ queryKey: ["agents"] }),
  workspaceListOptions: () => ({ queryKey: ["workspaces"] }),
  memberListOptions: () => ({ queryKey: ["members"] }),
}));
// The settings chrome renders a workspace scope badge, which reads the current
// workspace; a stable fake keeps the tab renderable on its own.
vi.mock("@multica/core/paths", () => ({
  useCurrentWorkspace: () => ({ id: "workspace-1", name: "Acme", slug: "acme", issue_prefix: "ACM" }),
}));
vi.mock("@multica/core/api", () => ({
  api: {
    saveJiraConnection: mockSave,
    testJiraConnection: mockTest,
    validateJiraWebhook: mockValidateWebhook,
    deleteJiraConnection: mockDelete,
    setJiraConnectionStatus: vi.fn(),
    listJiraStatuses: vi.fn(),
  },
}));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

import { JiraTab } from "./jira-tab";

const TEST_RESOURCES = { en: { common: enCommon, settings: enSettings } };

function Wrapper({ children }: { children: ReactNode }) {
  return (
    <I18nProvider locale="en" resources={TEST_RESOURCES}>
      {children}
    </I18nProvider>
  );
}

function renderTab() {
  return render(<JiraTab />, { wrapper: Wrapper });
}

beforeEach(() => {
  vi.clearAllMocks();
  connectionRef.current = {
    available: true,
    configured: true,
    can_manage: true,
    connection: null,
  };
});

describe("JiraTab", () => {
  it("pre-fills the default JQL and saves the connection", async () => {
    mockSave.mockResolvedValue({ connection: {} });
    const user = userEvent.setup();
    renderTab();

    const jql = screen.getByDisplayValue("assignee = currentUser() ORDER BY updated ASC");
    expect(jql).toBeTruthy();

    await user.type(screen.getByPlaceholderText("https://example.atlassian.net"), "https://acme.atlassian.net");
    await user.type(screen.getByPlaceholderText("you@example.com"), "me@acme.test");
    // The token field has no placeholder until one is stored, so select it by type.
    await user.type(document.querySelector('input[type="password"]')!, "api-token");
    await user.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => expect(mockSave).toHaveBeenCalledTimes(1));
    const body = mockSave.mock.calls[0]![1] as Record<string, unknown>;
    expect(body.base_url).toBe("https://acme.atlassian.net");
    expect(body.email).toBe("me@acme.test");
    expect(body.api_token).toBe("api-token");
    expect(body.jql).toBe("assignee = currentUser() ORDER BY updated ASC");
  });

  it("requires a token for a brand-new connection", async () => {
    const user = userEvent.setup();
    renderTab();

    await user.type(screen.getByPlaceholderText("https://example.atlassian.net"), "https://acme.atlassian.net");
    await user.type(screen.getByPlaceholderText("you@example.com"), "me@acme.test");
    await user.click(screen.getByRole("button", { name: "Save" }));

    // The save is refused client-side, so the API is never called.
    expect(mockSave).not.toHaveBeenCalled();
  });

  it("does not require a token when one is already stored", async () => {
    connectionRef.current.connection = {
      id: "c1",
      base_url: "https://acme.atlassian.net",
      email: "me@acme.test",
      has_token: true,
      jql: "assignee = currentUser() ORDER BY updated ASC",
      initial_lookback_hours: 24,
      poll_interval_minutes: 3,
      status: "paused",
      status_map: [],
    };
    mockSave.mockResolvedValue({ connection: {} });
    const user = userEvent.setup();
    renderTab();

    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(mockSave).toHaveBeenCalledTimes(1));
    // A blank token is omitted so the server keeps the stored one.
    const body = mockSave.mock.calls[0]![1] as Record<string, unknown>;
    expect(body.api_token).toBeUndefined();
  });

  it("warns when the webhook is a create-issue autopilot", async () => {
    mockValidateWebhook.mockResolvedValue({
      autopilot_id: "a1",
      autopilot_name: "Jira handoff",
      execution_mode: "create_issue",
      usable: false,
    });
    const user = userEvent.setup();
    renderTab();

    await user.type(
      screen.getByPlaceholderText("https://.../api/webhooks/autopilots/awt_..."),
      "https://multica.test/api/webhooks/autopilots/awt_x",
    );
    await user.click(screen.getByRole("button", { name: "Check" }));

    // The trap this exists for: a create-issue autopilot files a new issue per
    // change, which is exactly the duplicate behaviour the integration avoids.
    await waitFor(() =>
      expect(screen.getByText(/files a new issue on every change/i)).toBeTruthy(),
    );
  });

  it("confirms a run-only webhook", async () => {
    mockValidateWebhook.mockResolvedValue({
      autopilot_id: "a1",
      autopilot_name: "Jira review",
      execution_mode: "run_only",
      usable: true,
    });
    const user = userEvent.setup();
    renderTab();

    await user.type(
      screen.getByPlaceholderText("https://.../api/webhooks/autopilots/awt_..."),
      "https://multica.test/api/webhooks/autopilots/awt_x",
    );
    await user.click(screen.getByRole("button", { name: "Check" }));

    await waitFor(() => expect(screen.getByText(/Jira review · run_only/)).toBeTruthy());
  });

  it("hides the form when the deployment has no Jira key", () => {
    connectionRef.current = { available: false, configured: false, can_manage: true, connection: null };
    renderTab();
    expect(screen.getByText("MULTICA_JIRA_SECRET_KEY")).toBeTruthy();
    expect(screen.queryByPlaceholderText("https://example.atlassian.net")).toBeNull();
  });

  it("shows the stored mapping rows", () => {
    connectionRef.current.connection = {
      id: "c1",
      base_url: "https://acme.atlassian.net",
      email: "me@acme.test",
      has_token: true,
      jql: "assignee = currentUser() ORDER BY updated ASC",
      initial_lookback_hours: 24,
      poll_interval_minutes: 3,
      status: "active",
      status_map: [{ jira_status_name: "Resolved", multica_status_key: "in_review" }],
    };
    renderTab();
    expect(screen.getByDisplayValue("Resolved")).toBeTruthy();
  });
});
