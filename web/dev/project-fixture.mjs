// Explicit fixture builder for the current Project API. The callback accepts
// (path, body, method); this never forwards a removed Workspace roots request.
// `focus` selects the Project roots the Workspace follows; the page opens the
// focus path as its first context (docs/api.md v1.31 employment of focus).
export async function createProjectFixture(request, name, roots, { focus } = {}) {
  const {project, workspace} = await request('/api/projects', {name, path: roots[0]}, 'POST');
  for (const path of roots.slice(1)) await request(`/api/projects/${project.id}/roots`, {path}, 'POST');
  return request(`/api/workspaces/${workspace.id}`, {name, ...(focus ? {focus} : {})}, 'PUT');
}
