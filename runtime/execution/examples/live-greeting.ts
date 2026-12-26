import * as z from "zod/mini";
import { app, fused, useFunction } from "@fused/unified-app";
import { fused as ops } from "@fused/operations";

export default app("live-greeting", { version: "1.0.0" }, () => {
  // Route the selected operation through Engine before recording searchable data.
  const greet = useFunction({
    input: z.object({ name: z.string() }),
    output: z.object({ greeting: z.string() }),
    searchable: ["name"],
    async execute({ input }) {
      const result = await ops.greeting.greet({ name: input.name });
      await fused.db.set({ name: input.name });
      return { greeting: result.greeting };
    },
  });
  return { greet };
});
