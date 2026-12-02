/**
 * Minimal stand-in for the Supabase query builder. Every chained call returns
 * the same builder, and awaiting it resolves to the given rows (RPCs to
 * `rpcRows`), which is all the pages need to render.
 */
export function supabaseStub(rows: unknown[] = [], rpcRows: unknown[] = rows) {
  const resolving = (data: unknown[]) => {
    const result = { data, error: null };
    const builder: object = new Proxy(
      {},
      {
        get(_target, prop) {
          if (prop === "then") {
            return (resolve: (value: typeof result) => unknown) => Promise.resolve(result).then(resolve);
          }
          return () => builder;
        },
      },
    );
    return builder;
  };
  return {
    from: () => resolving(rows),
    rpc: () => resolving(rpcRows),
    auth: {
      getSession: async () => ({ data: { session: null } }),
      onAuthStateChange: () => ({ data: { subscription: { unsubscribe() {} } } }),
    },
  };
}
