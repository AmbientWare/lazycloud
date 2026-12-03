import { Activity, DollarSign, MessageSquare, Server, Users } from "lucide-react";

import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useMediaQuery } from "@/hooks/use-media-query";

import { FeedbackSettings } from "./FeedbackSettings";
import { FleetSettings } from "./FleetSettings";
import { MetricsSettings } from "./MetricsSettings";
import { SpendSettings } from "./SpendSettings";
import { UsersSettings } from "./UsersSettings";

const sections = [
  { value: "metrics", label: "Metrics", icon: Activity },
  { value: "users", label: "Users", icon: Users },
  { value: "fleet", label: "Fleet", icon: Server },
  { value: "spend", label: "Spend", icon: DollarSign },
  { value: "feedback", label: "Feedback", icon: MessageSquare },
] as const;

export function AdminSettings() {
  const desktop = useMediaQuery("(min-width: 640px)");
  return (
    <Tabs
      defaultValue="metrics"
      orientation={desktop ? "vertical" : "horizontal"}
      className="flex min-h-0 flex-1 flex-col gap-3 sm:flex-row"
    >
      <TabsList
        aria-label="Administration"
        className="shrink-0 justify-start sm:h-auto sm:w-32 sm:flex-col sm:items-stretch sm:border-0"
      >
        {sections.map(({ value, label, icon: Icon }) => (
          <TabsTrigger
            key={value}
            value={value}
            className="flex items-center justify-start gap-2 sm:mb-0 sm:h-9 sm:border-b-0 sm:border-l-2 sm:data-[state=active]:bg-muted/50"
          >
            <Icon className="hidden size-3.5 sm:block" aria-hidden="true" />
            {label}
          </TabsTrigger>
        ))}
      </TabsList>
      <TabsContent value="metrics" className="flex min-h-0 min-w-0 flex-1 flex-col">
        <MetricsSettings />
      </TabsContent>
      <TabsContent value="users" className="flex min-h-0 min-w-0 flex-1 flex-col">
        <UsersSettings />
      </TabsContent>
      <TabsContent value="fleet" className="flex min-h-0 min-w-0 flex-1 flex-col">
        <FleetSettings />
      </TabsContent>
      <TabsContent value="spend" className="flex min-h-0 min-w-0 flex-1 flex-col">
        <SpendSettings />
      </TabsContent>
      <TabsContent value="feedback" className="flex min-h-0 min-w-0 flex-1 flex-col">
        <FeedbackSettings />
      </TabsContent>
    </Tabs>
  );
}
