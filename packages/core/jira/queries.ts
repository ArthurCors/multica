import { queryOptions } from "@tanstack/react-query";
import { api } from "../api";

export const jiraKeys = {
  all: (wsId: string) => ["jira", wsId] as const,
  connection: (wsId: string) => [...jiraKeys.all(wsId), "connection"] as const,
  statuses: (wsId: string) => [...jiraKeys.all(wsId), "statuses"] as const,
};

export const jiraConnectionOptions = (wsId: string) =>
  queryOptions({
    queryKey: jiraKeys.connection(wsId),
    queryFn: () => api.getJiraConnection(wsId),
    enabled: !!wsId,
  });

/**
 * The Jira site's own statuses plus the suggested map. Not under the connection
 * key: it is a live read of the Jira site, so it is fetched when the user opens
 * the map editor rather than on every settings page load.
 */
export const jiraStatusesOptions = (wsId: string) =>
  queryOptions({
    queryKey: jiraKeys.statuses(wsId),
    queryFn: () => api.listJiraStatuses(wsId),
    enabled: !!wsId,
    staleTime: 5 * 60_000,
  });
