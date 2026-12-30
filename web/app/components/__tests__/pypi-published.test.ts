import { describe, expect, it } from "vitest";
import { mountSuspended } from "@nuxt/test-utils/runtime";
import PackageBadges from "../PackageBadges.vue";
import PackageLoadError from "../PackageLoadError.vue";
import PackageMaintainers from "../PackageMaintainers.vue";
import type { PackageData } from "~/types/api";

// PEP 792's published reason example. PyPI does not currently serve a reason.
const reason = "the project is haunted";

describe("published PyPI project data", () => {
  it("links to the PyPI account with its publishing role beside it", async () => {
    // PyPI's JSON for httpx records these accounts separately from package contacts.
    const card = await mountSuspended(PackageMaintainers, {
      props: {
        maintainers: [],
        pypiRoles: [
          { user: "lovelydinosaur", role: "Owner" },
          { user: "cagil", role: "Maintainer" },
        ],
      },
    });
    const accounts = card.findAll("li").map((row) => ({
      user: row.get("a").text(),
      href: row.get("a").attributes("href"),
      role: row.get("span").text(),
    }));
    expect(accounts).toEqual([
      { user: "lovelydinosaur", href: "https://pypi.org/user/lovelydinosaur/", role: "Owner" },
      { user: "cagil", href: "https://pypi.org/user/cagil/", role: "Maintainer" },
    ]);
  });

  it("prints the supplied reason next to a package status badge", async () => {
    // typed-ast is archived in the recorded Simple response. Add the PEP's reason
    // to exercise the badge path without claiming PyPI published one for typed-ast.
    const badge = await mountSuspended(PackageBadges, {
      props: {
        pkg: { name: "typed-ast", version: "1.5.5" } as PackageData,
        extras: {
          package: "typed-ast",
          type_support: { status: "untyped" },
          conda_forge: null,
          project_status: { status: "archived", reason },
        },
      },
    });
    expect(badge.get('[data-testid="project-status-badge"]').text()).toBe("Archived on PyPI");
    expect(badge.get("p").text()).toBe(reason);
  });

  it("prints the supplied reason even when a quarantined package has no JSON page", async () => {
    const notFound = await mountSuspended(PackageLoadError, {
      props: {
        status: 404,
        name: "sampleproject",
        projectStatus: { status: "quarantined", reason },
      },
    });
    expect(notFound.findAll("p").map((paragraph) => paragraph.text())).toContain(reason);
  });
});
