import { defineRailway, github, project, service, volume } from "railway/iac";

// Railway infrastructure-as-code for the API service (replaces railway.json,
// whose Config as Code format Railway stops reading at its cutoff).
//
// Railway does not read this file on deploy. It is applied from a machine with
// the Railway CLI, one environment at a time:
//   cd .railway && npm ci && cd ..
//   railway config plan  --environment staging
//   railway config apply --environment staging
// Variables stay unmanaged: this file never reads, writes or deletes them.
//
// This repository manages only its own resources in the environment. Other
// repositories export their own partial name.
// See https://docs.railway.com/infrastructure-as-code#multi-repo-projects
export const partial = "EZ-Money-BE";

export default defineRailway((ctx) => {
  const production = ctx.isEnvironment("production");

  // Receipt and feedback uploads live on this volume. Leaving it out of the
  // file makes apply detach it.
  const uploads = volume("ez-money-be-volume", { region: "ams", sizeMB: 5000 });

  const EZMoneyBE = service("EZ-Money-BE", {
    // Production deploys main; staging deploys the integration branch.
    source: github("nishant670/finnri-api", {
      branch: production ? "main" : "testing/receipts-and-statements",
      checkSuites: false,
    }),
    build: { buildEnvironment: "V3", builder: "DOCKERFILE", dockerfilePath: "Dockerfile" },
    // Migrations run before the new release takes traffic (cmd/migrate).
    preDeploy: "/app/migrate",
    healthcheck: "/health",
    healthcheckTimeout: 300,
    // Restart policy is left at Railway's default, ON_FAILURE with 10 retries
    // (what railway.json set). Railway stores the default as empty, so writing
    // it here shows up as a change on every plan.
    // Exactly one replica: see RAILWAY_NOTES.md.
    replicas: { ams: 1 },
    // Custom domains are added in the dashboard; listing one here only keeps it.
    ...(production ? { domains: ["api.finnri.app"] } : {}),
    networking: { privateNetworkEndpoint: "ez-money-be" },
    volumeMounts: { "/app/uploads": uploads },
  });

  return project("sincere-eagerness", {
    variables: { managed: false },
    resources: [uploads, EZMoneyBE],
  });
});
