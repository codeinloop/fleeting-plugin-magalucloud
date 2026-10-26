const NAME = "fleeting-plugin-magalucloud";

function requireEnv(name) {
  const value = process.env[name];
  if (!value) {
    throw new Error(`${name} is not set: run this in a GitLab CI/CD tag pipeline`);
  }
  return value;
}

const tag = requireEnv("CI_COMMIT_TAG");
const apiUrl = requireEnv("CI_API_V4_URL");
const projectId = requireEnv("CI_PROJECT_ID");
const projectUrl = requireEnv("CI_PROJECT_URL");
const jobToken = requireEnv("CI_JOB_TOKEN");

const projectApi = `${apiUrl}/projects/${encodeURIComponent(projectId)}`;
const releaseApi = `${projectApi}/releases/${encodeURIComponent(tag)}`;
const packageUrl = `${projectApi}/packages/generic/${NAME}/${tag}`;

const wantedLinks = [
  { name: `${NAME}-linux-amd64`, url: `${packageUrl}/${NAME}-linux-amd64`, link_type: "package" },
  { name: `${NAME}-linux-arm64`, url: `${packageUrl}/${NAME}-linux-arm64`, link_type: "package" },
  { name: "SHA256SUMS", url: `${packageUrl}/SHA256SUMS`, link_type: "other" },
  { name: "SHA256SUMS.bundle", url: `${packageUrl}/SHA256SUMS.bundle`, link_type: "other" },
];

function networkDetail(error) {
  const cause = error.cause;
  if (!cause) {
    return error.message;
  }
  const code = cause.code ?? "";
  const message = cause.message || (cause.errors ?? []).map((inner) => inner.message).join("; ");
  if (code && message.includes(code)) {
    return `${error.message}: ${message}`;
  }
  return `${error.message}: ${[code, message].filter(Boolean).join(" ")}`;
}

async function call(method, url, body) {
  const headers = { "JOB-TOKEN": jobToken };
  if (body !== undefined) {
    headers["Content-Type"] = "application/json";
  }
  let response;
  try {
    response = await fetch(url, {
      method,
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
    });
  } catch (error) {
    throw new Error(`${method} ${url} failed: ${networkDetail(error)}`);
  }
  const text = await response.text();
  let data = text;
  try {
    data = text ? JSON.parse(text) : null;
  } catch {
  }
  return { status: response.status, data };
}

function expect(result, status, action) {
  if (result.status !== status) {
    const detail = typeof result.data === "string" ? result.data : JSON.stringify(result.data);
    throw new Error(`could not ${action}: HTTP ${result.status} ${detail}`);
  }
  return result.data;
}

async function ensureRelease() {
  const found = await call("GET", releaseApi);
  if (found.status === 200) {
    console.log(`Release ${tag} exists; keeping its name and notes.`);
    return;
  }
  if (found.status !== 404) {
    expect(found, 200, `read the release ${tag}`);
  }
  console.log(`Release ${tag} does not exist; creating it.`);
  const created = await call("POST", `${projectApi}/releases`, {
    tag_name: tag,
    name: tag,
    description: `Release ${tag}. See the [commits](${projectUrl}/-/commits/${tag}) for the changes.`,
  });
  if (created.status === 409) {
    console.log(`Release ${tag} was created in the meantime; keeping it.`);
    return;
  }
  expect(created, 201, `create the release ${tag}`);
}

async function ensureLinks() {
  const links = expect(await call("GET", `${releaseApi}/assets/links?per_page=100`), 200, "list the release links");
  for (const want of wantedLinks) {
    const have = links.find((link) => link.name === want.name) ?? links.find((link) => link.url === want.url);
    if (!have) {
      expect(await call("POST", `${releaseApi}/assets/links`, want), 201, `add the link ${want.name}`);
      console.log(`Added link ${want.name}`);
    } else if (have.name === want.name && have.url === want.url && have.link_type === want.link_type) {
      console.log(`Link ${want.name} is already up to date`);
    } else {
      expect(await call("PUT", `${releaseApi}/assets/links/${have.id}`, want), 200, `update the link ${want.name}`);
      console.log(`Updated link ${want.name}`);
    }
  }
}

try {
  await ensureRelease();
  await ensureLinks();
  console.log(`Release ${tag}: ${projectUrl}/-/releases/${encodeURIComponent(tag)}`);
} catch (error) {
  console.error(error.message);
  process.exitCode = 1;
}
