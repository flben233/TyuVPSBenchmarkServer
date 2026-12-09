from fastapi import FastAPI

from deals.router import router as deals_router
from webssh.router import router as webssh_router

app = FastAPI(title="Lolicon VPS LLM")
app.include_router(webssh_router)
app.include_router(deals_router)


if __name__ == "__main__":
    import uvicorn

    uvicorn.run(app, host="0.0.0.0", port=18000)
