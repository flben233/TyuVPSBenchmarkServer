from fastapi import FastAPI

from deals.router import router as deals_router
from deals.tasks import lifespan, router as tasks_router
from webssh.router import router as webssh_router

app = FastAPI(title="Lolicon VPS LLM", lifespan=lifespan)
app.include_router(webssh_router)
app.include_router(deals_router)
app.include_router(tasks_router)


if __name__ == "__main__":
    import uvicorn

    uvicorn.run(app, host="0.0.0.0", port=18000)
