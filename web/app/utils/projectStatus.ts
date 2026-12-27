import type { ProjectStatus } from "~/types/api";

export interface ProjectStatusNotice {
  status: "archived" | "deprecated" | "quarantined";
  label: string;
  description: string;
}

const NOTICES: Record<ProjectStatusNotice["status"], Omit<ProjectStatusNotice, "status">> = {
  archived: {
    label: "Archived",
    description: "PyPI has archived this project: it is read-only and will get no new releases.",
  },
  deprecated: {
    label: "Deprecated",
    description: "PyPI marks this project as deprecated: prefer an alternative where one exists.",
  },
  quarantined: {
    label: "Quarantined",
    description: "PyPI has quarantined this project because it may be harmful. Do not install it.",
  },
};

// PEP 792 gives a project one of four statuses. "active" needs no notice, and
// a status this code does not know is ignored rather than guessed at.
export function describeProjectStatus(
  status: ProjectStatus | null | undefined,
): ProjectStatusNotice | undefined {
  const key = status?.status;
  if (key !== "archived" && key !== "deprecated" && key !== "quarantined") return undefined;
  return { status: key, ...NOTICES[key] };
}
