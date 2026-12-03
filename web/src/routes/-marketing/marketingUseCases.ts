type MarketingUseCase = {
  id: string;
  title: string;
  cardSummary: string;
  imageSrc: `/use-cases/${string}.webp`;
};

export const marketingUseCases = [
  {
    id: "company-site",
    title: "Launch a company website",
    cardSummary: "Pages and a waitlist form that stores signups and emails a confirmation.",
    imageSrc: "/use-cases/company-site-dark.webp",
  },
  {
    id: "image-studio",
    title: "Generate images on a GPU",
    cardSummary: "A web app that generates images, streams progress and keeps a gallery.",
    imageSrc: "/use-cases/image-studio-dark.webp",
  },
  {
    id: "purchase-approvals",
    title: "Approve purchase requests",
    cardSummary: "An internal tool where requests are submitted, decided and posted to Slack.",
    imageSrc: "/use-cases/purchase-approvals-dark.webp",
  },
  {
    id: "lora-fine-tune",
    title: "Fine-tune an LLM with LoRA",
    cardSummary: "Train a text-to-SQL adapter, score it against the base model, serve both.",
    imageSrc: "/use-cases/lora-fine-tune-dark.webp",
  },
  {
    id: "revenue-dashboard",
    title: "Track revenue live",
    cardSummary: "A sales page that refreshes itself from Stripe every 15 minutes.",
    imageSrc: "/use-cases/revenue-dashboard-dark.webp",
  },
  {
    id: "coding-agents",
    title: "Turn issues into pull requests",
    cardSummary: "Agents work labeled issues in sandboxes and are scored nightly.",
    imageSrc: "/use-cases/coding-agents-dark.webp",
  },
  {
    id: "weekly-reports",
    title: "Send a weekly report",
    cardSummary: "A Monday schedule that queries your database and sends the summary.",
    imageSrc: "/use-cases/weekly-reports-dark.webp",
  },
  {
    id: "video-highlights",
    title: "Cut highlight clips from video",
    cardSummary: "Transcribe, pick highlights with an LLM and cut clips in parallel.",
    imageSrc: "/use-cases/video-highlights-dark.webp",
  },
  {
    id: "invoice-reader",
    title: "Turn invoices into rows",
    cardSummary: "An API that reads invoice PDFs into checked rows and a CSV.",
    imageSrc: "/use-cases/invoice-reader-dark.webp",
  },
] as const satisfies readonly MarketingUseCase[];
