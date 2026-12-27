export type RunModeExample = {
  key: "apis" | "functions" | "sandboxes" | "services" | "pods" | "schedules";
  label: string;
  name: string;
  local: {
    description: string;
    state: string;
    inspector: string;
  };
  cloud: {
    description: string;
  };
  deployment: {
    description: string;
    kind: string;
    status: string;
    footer: string;
  };
};

export const runModeExamples: RunModeExample[] = [
  {
    key: "apis",
    label: "APIs",
    name: "count_words",
    local: {
      description: "Step through your function with local inputs and your usual debugger.",
      state: "Breakpoint",
      inspector: "Variables",
    },
    cloud: {
      description: "Call the function on cloud compute and inspect its returned value.",
    },
    deployment: {
      description: "Publish the function as an HTTPS endpoint for your application.",
      kind: "POST",
      status: "200",
      footer: "Ready for requests",
    },
  },
  {
    key: "functions",
    label: "Functions",
    name: "total_sales",
    local: {
      description: "Test calculations against a small batch of local data.",
      state: "Breakpoint",
      inspector: "Inputs",
    },
    cloud: {
      description: "Send the batch to a cloud CPU and retrieve the result.",
    },
    deployment: {
      description: "Deploy a function that your app can call whenever it needs compute.",
      kind: "Function",
      status: "Result",
      footer: "Ready for calls",
    },
  },
  {
    key: "sandboxes",
    label: "Sandboxes",
    name: "workspace",
    local: {
      description: "Define the workspace and prepare the files your agent will use.",
      state: "Definition",
      inspector: "Files",
    },
    cloud: {
      description: "Start an isolated workspace and run your agent's tests inside it.",
    },
    deployment: {
      description: "Make the sandbox definition available for agents to create workspaces.",
      kind: "Sandbox",
      status: "Exit 0",
      footer: "Workspace available",
    },
  },
  {
    key: "services",
    label: "Services",
    name: "web",
    local: {
      description: "Build your web app and check its routes on localhost.",
      state: "Local server",
      inspector: "Request",
    },
    cloud: {
      description: "Start the service on cloud compute and check its HTTP response.",
    },
    deployment: {
      description: "Publish the complete app with its routes and middleware.",
      kind: "Web app",
      status: "HTTPS",
      footer: "Accepting requests",
    },
  },
  {
    key: "pods",
    label: "Pods",
    name: "web",
    local: {
      description: "Run your process locally and choose the port to expose.",
      state: "Definition",
      inspector: "Process",
    },
    cloud: {
      description: "Start the container on cloud compute and test its exposed port.",
    },
    deployment: {
      description: "Deploy your process as a pod with its configured ports.",
      kind: "Pod",
      status: "Process",
      footer: "Accepting connections",
    },
  },
  {
    key: "schedules",
    label: "Schedules",
    name: "heartbeat",
    local: {
      description: "Call the scheduled function directly while you develop it.",
      state: "Breakpoint",
      inspector: "Schedule",
    },
    cloud: {
      description: "Trigger one cloud run to check the job before enabling its schedule.",
    },
    deployment: {
      description: "Deploy the schedule so the job runs automatically each day.",
      kind: "Cron",
      status: "Last run",
      footer: "Schedule active",
    },
  },
];
