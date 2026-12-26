import { z } from "zod";
import { app, fused, useFunction } from "@fused/unified-app";

export default app("crm-fixture", { version: "1.0.0" }, () => {
  // The fixture exercises the sandbox bridge, searchable paths, and runtime output validation.
  const create = useFunction({
    input: z.object({ name: z.string() }),
    output: z.object({ customerId: z.string() }),
    searchable: ["customerId"],
    async execute({ input }) {
      const customer = await fused.fetch({ service: "crm", operation: "create", input: { name: input.name }, selector: { environment: "prod" } });
      await fused.db.set({ customerId: (customer as { id: string }).id });
      return { customerId: (customer as { id: string }).id };
    },
  });
  return { create };
});
