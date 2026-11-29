package com.example.project

const val MAX_RETRY = 3
val defaultName = "x"
typealias Handler = (String) -> Unit

data class AdInfo(val id: Long, val title: String)

sealed class Result {
    object Loading : Result()
    data class Success(val data: String) : Result()
}

enum class Mode {
    FAST,
    SLOW
}

class Loader(private val ctx: Context) : Base() {
    private var count = 0
    companion object {
        fun create(): Loader = Loader(Context())
    }
    override suspend fun load(id: Long): AdInfo {
        val local = 1
        return AdInfo(id, "")
    }
}

fun String.toAdId(): Long = toLong()
fun <T> List<T>.second(): T = this[1]
